#!/usr/bin/env python3
"""Measure paired cold and warm chat streams on the Kind assistant fixture."""

import argparse
import base64
from contextlib import closing, contextmanager
from http.client import HTTPConnection
import json
import re
import selectors
import statistics
import subprocess
import sys
import time
from pathlib import Path


MODEL = "internal-assistant"
REQUEST = {
    "model": MODEL,
    "stream": True,
    "stream_options": {"include_usage": True},
    "chat_template_kwargs": {"enable_thinking": False},
    "cache_prompt": False,
    "temperature": 0,
    "max_tokens": 96,
    "messages": [
        {
            "role": "system",
            "content": (
                "You are an internal IT help desk assistant. Use only this policy: "
                "Employees request VPN access in the Service Desk under Access Requests. "
                "Their manager must approve the request. IT provisions access within "
                "one business day after approval."
            ),
        },
        {
            "role": "user",
            "content": (
                "How do I get VPN access? Include the request location, approver, "
                "and timing in three short bullets."
            ),
        },
    ],
}


def kubectl(command, *args):
    return json.loads(subprocess.check_output([*command, *args, "-o", "json"], timeout=10))


@contextmanager
def forward(command, service, port):
    process = subprocess.Popen(
        [*command, "port-forward", "--address", "127.0.0.1", f"svc/{service}", f":{port}"],
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
        text=True,
    )
    try:
        with selectors.DefaultSelector() as selector:
            selector.register(process.stdout, selectors.EVENT_READ)
            if not selector.select(timeout=20):
                raise RuntimeError(f"Timed out forwarding {service}")
            line = process.stdout.readline()
        match = re.match(r"Forwarding from 127\.0\.0\.1:(\d+)", line)
        if match is None:
            raise RuntimeError(f"Could not forward {service}: {line.strip()}")
        yield int(match[1])
    finally:
        process.terminate()
        try:
            process.communicate(timeout=5)
        except subprocess.TimeoutExpired:
            process.kill()
            process.communicate()


def deployment_state(command):
    items = kubectl(command, "get", "modeldeployment,deployment,pod")["items"]
    named = {(item["kind"], item["metadata"]["name"]): item for item in items}
    model = named["ModelDeployment", MODEL]
    primary = named["Deployment", f"{MODEL}-primary"]
    pods = [item for item in items if item["kind"] == "Pod"]
    serving = [
        item for item in pods
        if item["metadata"].get("labels", {}).get("llmcp.io/model-deployment") == MODEL
    ]
    activators = [item for item in pods if "llmcp.io/activation" in item["metadata"].get("labels", {})]
    return {
        "phase": model.get("status", {}).get("activation", {}).get("phase"),
        "awake_budget": model["spec"]["replicas"],
        "desired": primary["spec"]["replicas"],
        "ready": primary.get("status", {}).get("readyReplicas", 0),
        "engine_pod_uids": [item["metadata"]["uid"] for item in serving],
        "activator_pods": len(activators),
        "engine_image_ids": [
            container["imageID"] for item in serving
            for container in item.get("status", {}).get("containerStatuses", [])
            if container["name"] == "engine"
        ],
    }


def wait_for_zero(command):
    deadline = time.monotonic() + 120
    state = deployment_state(command)
    while time.monotonic() < deadline:
        if (state["phase"] == "Dormant" and state["awake_budget"] == 1 and
                state["desired"] == 0 and not state["engine_pod_uids"] and state["activator_pods"] == 1):
            return state, time.monotonic_ns()
        time.sleep(0.25)
        state = deployment_state(command)
    raise RuntimeError(f"Did not reach physical zero: {state}")


def metric(port, token):
    with closing(HTTPConnection("127.0.0.1", port, timeout=5)) as connection:
        connection.request("GET", "/metrics", headers={"Authorization": f"Bearer {token}"})
        response = connection.getresponse()
        if response.status != 200:
            raise RuntimeError(f"Activation metrics returned HTTP {response.status}")
        fields = {}
        for line in response.read().decode().splitlines():
            if line.startswith("llmcp_activation_queue_wait_seconds_"):
                key, value = line.rsplit(maxsplit=1)
                fields[key.split("{", maxsplit=1)[0]] = float(value)
    return fields["llmcp_activation_queue_wait_seconds_count"], fields["llmcp_activation_queue_wait_seconds_sum"]


def milliseconds(started, ended):
    return round((ended - started) / 1_000_000, 3)


def stream_chat(port):
    first_event = None
    done = None
    content = []
    offsets = []
    usage = {}
    started = time.monotonic_ns()
    with closing(HTTPConnection("127.0.0.1", port, timeout=100)) as connection:
        connection.request(
            "POST", "/v1/chat/completions", body=json.dumps(REQUEST), headers={"Content-Type": "application/json"}
        )
        response = connection.getresponse()
        if response.status != 200 or not response.getheader("Content-Type", "").startswith("text/event-stream"):
            raise RuntimeError(f"Expected HTTP 200 SSE, received {response.status}: {response.read(768)!r}")
        for line in response:
            arrived = time.monotonic_ns()
            if not line.startswith(b"data:"):
                continue
            if first_event is None:
                first_event = arrived
            data = line[5:].strip()
            if data == b"[DONE]":
                done = arrived
                break
            event = json.loads(data)
            usage = event.get("usage") or usage
            for choice in event.get("choices", []):
                fragment = choice.get("delta", {}).get("content")
                if fragment:
                    offsets.append(milliseconds(started, arrived))
                    content.append(fragment)
    if done is None or len(offsets) < 2 or offsets[-1] <= offsets[0]:
        raise RuntimeError("The chat did not complete with incremental content and an SSE [DONE] marker")
    return {
        "http_status": 200,
        "first_sse_event_ms": milliseconds(started, first_event),
        "first_visible_content_ms": offsets[0],
        "last_visible_content_ms": offsets[-1],
        "done_ms": milliseconds(started, done),
        "content_frames": len(offsets),
        "content_frame_offsets_ms": offsets,
        "usage": usage,
        "answer": "".join(content).strip(),
    }, done


def run(command, public, admin, token, pairs):
    results = []
    for index in range(1, pairs + 1):
        wait_for_zero(command)
        baseline = metric(admin, token)
        cold, _ = stream_chat(public)
        awake = deployment_state(command)
        after_cold = metric(admin, token)
        warm, done = stream_chat(public)
        after_warm = metric(admin, token)
        after_stream = deployment_state(command)
        if (awake["ready"] != 1 or len(awake["engine_pod_uids"]) != 1 or
                awake["engine_pod_uids"] != after_stream["engine_pod_uids"]):
            raise RuntimeError("The warm request must reuse the same single ready pod")
        if after_cold[0] - baseline[0] != 1 or after_warm != after_cold:
            raise RuntimeError("Expected one queued cold request and one unqueued warm request")
        zero, observed = wait_for_zero(command)
        result = {
            "pair": index,
            "cold": cold,
            "warm": warm,
            "activator_queue_ms": round((after_cold[1] - baseline[1]) * 1000, 3),
            "warm_done_to_physical_zero_ms": milliseconds(done, observed),
            "engine_pod_uid": awake["engine_pod_uids"][0],
            "engine_image_ids": awake["engine_image_ids"],
            "final_state": zero,
        }
        results.append(result)
        print(
            f"Pair {index}: cold {cold['first_visible_content_ms']:.1f} ms, "
            f"warm {warm['first_visible_content_ms']:.1f} ms, "
            f"zero {result['warm_done_to_physical_zero_ms']:.1f} ms",
            flush=True,
        )
    if len({result["engine_pod_uid"] for result in results}) != pairs:
        raise RuntimeError("Every cold request must start a fresh engine pod")
    return results


def main():
    cli = argparse.ArgumentParser(description=__doc__)
    cli.add_argument("--context", required=True)
    cli.add_argument("--namespace", required=True)
    cli.add_argument("--pairs", type=int, default=5)
    cli.add_argument("--output", type=Path, required=True)
    args = cli.parse_args()
    if not args.context.startswith("kind-llmcp-activation-") or args.pairs < 1:
        cli.error("use a dedicated kind-llmcp-activation-* cluster and at least one pair")
    cluster = ["kubectl", "--context", args.context]
    nodes = kubectl(cluster, "get", "nodes")["items"]
    node_prefix = f"kind://docker/{args.context.removeprefix('kind-')}/"
    if not nodes or any(not node["spec"].get("providerID", "").startswith(node_prefix) for node in nodes):
        cli.error("the context must point to the named Docker-backed Kind cluster")
    command = [*cluster, "-n", args.namespace]
    wait_for_zero(command)
    services = kubectl(command, "get", "svc")["items"]
    admin = next(
        item["metadata"]["name"] for item in services
        if any(port["name"] == "control" for port in item["spec"]["ports"])
    )
    token = base64.b64decode(kubectl(command, "get", "secret", "activation-control")["data"]["token"]).decode()
    with forward(command, MODEL, 8080) as public_port, forward(command, admin, 9090) as admin_port:
        results = run(command, public_port, admin_port, token, args.pairs)
    evidence = {
        "kubernetes": nodes[0]["status"]["nodeInfo"]["kubeletVersion"],
        "architecture": nodes[0]["status"]["nodeInfo"]["architecture"],
        "node_count": len(nodes),
        "request": REQUEST,
        "cold_median_ms": statistics.median(result["cold"]["first_visible_content_ms"] for result in results),
        "warm_median_ms": statistics.median(result["warm"]["first_visible_content_ms"] for result in results),
        "pairs": results,
    }
    args.output.write_text(json.dumps(evidence, indent=2) + "\n")


if __name__ == "__main__":
    try:
        main()
    except (RuntimeError, OSError, ValueError, KeyError, subprocess.SubprocessError) as error:
        sys.exit(str(error))
