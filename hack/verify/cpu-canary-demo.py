#!/usr/bin/env python3
"""Measure CPU llama.cpp canary exposure and trigger an in-place latency regression."""

import argparse
import json
import math
import re
import selectors
import subprocess
import threading
import time
from concurrent.futures import ThreadPoolExecutor
from contextlib import closing, contextmanager
from http.client import HTTPConnection, HTTPException
from pathlib import Path
from urllib.parse import urlencode

NAMESPACE = "llmcp-cpu-canary"
MODEL = "cpu-canary"
HOST = "cpu-canary.example.test"
PODS = f"llmcp.io/model-deployment={MODEL}"
PROXY = f"gateway.envoyproxy.io/owning-gateway-namespace={NAMESPACE},gateway.envoyproxy.io/owning-gateway-name={MODEL}"
PROBES = 128
CHAT = json.dumps(
    {
        "model": "support-assistant",
        "stream": True,
        "temperature": 0,
        "max_tokens": 6,
        "cache_prompt": False,
        "chat_template_kwargs": {"enable_thinking": False},
        "messages": [
            {
                "role": "system",
                "content": (
                    "You classify internal support tickets. Account requests go to Access, "
                    "printer and display requests go to Hardware, and policy questions go "
                    "to Help Desk. Reply with only the team name."
                ),
            },
            {"role": "user", "content": "My office printer is jammed. Which team can help?"},
        ],
    }
)


def execute(command, *args):
    return subprocess.check_output([*command, *args], text=True, timeout=20)


def get(command, *args):
    return json.loads(execute(command, "get", *args, "-o", "json"))


def wait_for(description, check, timeout=180):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        value = check()
        if value:
            return value
        time.sleep(0.5)
    raise RuntimeError(f"Timed out waiting for {description}")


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
                raise RuntimeError(f"Timed out forwarding Service {service}")
            line = process.stdout.readline()
        match = re.match(r"Forwarding from 127\.0\.0\.1:(\d+)", line)
        if match is None:
            raise RuntimeError(f"Could not forward Service {service}: {line.strip()}")
        yield int(match[1])
    finally:
        process.terminate()
        try:
            process.communicate(timeout=5)
        except subprocess.TimeoutExpired:
            process.kill()
            process.communicate()


def chat(port):
    started = time.monotonic()
    result = {"status": None, "done": False, "firstTextSeconds": None, "answer": ""}
    try:
        with closing(HTTPConnection("127.0.0.1", port, timeout=16)) as client:
            client.request(
                "POST",
                "/v1/chat/completions",
                body=CHAT,
                headers={
                    "Host": HOST,
                    "Content-Type": "application/json",
                    "User-Agent": "llmcp-cpu-canary-chat",
                },
            )
            response = client.getresponse()
            result["status"] = response.status
            if response.status == 200:
                for line in response:
                    if not line.startswith(b"data:"):
                        continue
                    data = line[5:].strip()
                    if data == b"[DONE]":
                        result["done"] = True
                        break
                    event = json.loads(data)
                    for choice in event.get("choices", []):
                        text = choice.get("delta", {}).get("content")
                        if text:
                            if result["firstTextSeconds"] is None:
                                result["firstTextSeconds"] = round(time.monotonic() - started, 3)
                            result["answer"] += text
    except (HTTPException, OSError, ValueError) as error:
        result["error"] = str(error)
    return result


def completed_chat(port):
    result = chat(port)
    if result["status"] != 200 or not result["done"] or result["firstTextSeconds"] is None:
        raise RuntimeError(f"Expected a complete real-model chat stream: {result}")
    return {key: result[key] for key in ("status", "done", "firstTextSeconds", "answer")}


def measure_route(namespace, envoy, port, weight, label):
    agent = f"llmcp-cpu-canary-{label}"
    connections = 0
    with closing(HTTPConnection("127.0.0.1", port, timeout=10)) as client:
        for _ in range(PROBES):
            if client.sock is None:
                connections += 1
            client.request("GET", "/v1/models", headers={"Host": HOST, "User-Agent": agent})
            reply = client.getresponse()
            if reply.status != 200 or reply.version != 11:
                raise RuntimeError(
                    f"Model-list probe failed at {weight}%: HTTP {reply.status}, version {reply.version}"
                )
            body = json.loads(reply.read())
            if not any(model["id"] == "support-assistant" for model in body["data"]):
                raise RuntimeError("Real model missing from a Gateway model-list response")
    if connections != 1:
        raise RuntimeError(f"Expected one client connection, used {connections}")

    def access_records():
        entries = []
        for line in execute(envoy, "logs", "-l", PROXY, "-c", "envoy", "--tail=-1").splitlines():
            if line.startswith("{"):
                entry = json.loads(line)
                if entry.get("user-agent") == agent:
                    entries.append(entry)
        return entries if len(entries) == PROBES else None

    records = wait_for(f"{PROBES} Envoy access records for {label}", access_records, timeout=20)
    variants = {
        pod["status"].get("podIP"): pod["metadata"]["labels"]["llmcp.io/variant"]
        for pod in get(namespace, "pods", "-l", PODS)["items"]
    }
    hits = [variants[entry["upstream_host"].rsplit(":", 1)[0].strip("[]")] for entry in records]
    candidate = hits.count("canary")
    observed = 100 * candidate / PROBES
    if (weight == 0 and candidate != 0) or (weight and abs(observed - weight) > 12):
        raise RuntimeError(f"Observed candidate share of {observed:.1f}% at the {weight}% rung")
    return {
        "requestedPercent": weight,
        "requests": PROBES,
        "candidateRequests": candidate,
        "primaryRequests": hits.count("primary"),
        "observedPercent": observed,
        "clientConnections": connections,
    }


def rung(namespace, weight):
    status = get(namespace, "modeldeployment", MODEL)["status"]
    state = status.get("canary", {})
    gateway = state.get("gateway", {})
    if (
        state.get("currentWeight") == weight
        and state.get("desiredWeight") == weight
        and gateway.get("routeReady")
        and gateway.get("primaryReadyReplicas") == 2
        and state.get("readyReplicas") == 1
    ):
        return state
    return None


def prometheus_p95(port, variant):
    labels = (
        f'namespace="{NAMESPACE}",model_deployment="{MODEL}",model="support-assistant",variant="{variant}"'
    )
    query = (
        f"histogram_quantile(0.95, sum by (le) (rate(llmcp_inference_ttft_seconds_bucket{{{labels}}}[30s])))"
    )
    with closing(HTTPConnection("127.0.0.1", port, timeout=5)) as client:
        client.request("GET", "/api/v1/query?" + urlencode({"query": query}))
        reply = client.getresponse()
        data = json.loads(reply.read())["data"]["result"]
    if len(data) != 1:
        raise RuntimeError(f"Missing scoped {variant} Prometheus TTFT")
    value = float(data[0]["value"][1])
    if not math.isfinite(value):
        raise RuntimeError(f"Scoped {variant} Prometheus TTFT is not finite")
    return value


def engine(pod):
    return next(
        container for container in pod["status"]["containerStatuses"] if container["name"] == "engine"
    )


def candidate_pod(namespace):
    (pod,) = get(namespace, "pods", "-l", f"{PODS},llmcp.io/variant=canary")["items"]
    return pod


def throttle(namespace, pod):
    patch = {
        "spec": {
            "containers": [
                {
                    "name": "engine",
                    "resources": {
                        "requests": {"cpu": "50m"},
                        "limits": {"cpu": "50m"},
                    },
                }
            ]
        }
    }
    pod_name = pod["metadata"]["name"]
    execute(
        namespace,
        "patch",
        "pod",
        pod_name,
        "--subresource=resize",
        "--type=strategic",
        "-p",
        json.dumps(patch),
    )

    def resize_applied():
        current = get(namespace, "pod", pod_name)
        running = engine(current)
        if (
            current["metadata"]["uid"] == pod["metadata"]["uid"]
            and running["ready"]
            and running["restartCount"] == engine(pod)["restartCount"]
            and running.get("resources", {}).get("limits", {}).get("cpu") == "50m"
        ):
            return {
                "podUID": current["metadata"]["uid"],
                "engineCPU": "50m",
                "engineReady": True,
                "engineRestartCount": running["restartCount"],
            }
        return None

    return wait_for("candidate CPU quota applied without a restart", resize_applied, timeout=25)


def run(namespace, envoy, port, prom, evidence):
    initial = get(namespace, "modeldeployment", MODEL)
    stable = initial["status"]["lastGoodRevision"]
    if initial["status"]["readyReplicas"] != 3 or initial["spec"]["engine"]["contextSize"] != 1024:
        raise RuntimeError("Start with a fresh fixture and three ready stable Pods")
    evidence["stableRevision"] = stable
    evidence["baselineChat"] = completed_chat(port)
    evidence["rungs"] = []
    stop = threading.Event()

    def generate():
        samples = []
        while not stop.is_set():
            samples.append(chat(port))
            stop.wait(0.35)
        return samples

    with ThreadPoolExecutor(max_workers=2) as pool:
        traffic = [pool.submit(generate) for _ in range(2)]
        try:
            execute(
                namespace,
                "patch",
                "modeldeployment",
                MODEL,
                "--type=merge",
                "-p",
                '{"spec":{"engine":{"contextSize":1536}}}',
            )
            candidate = None
            for weight in (25, 50, 75):
                state = wait_for(
                    f"acknowledged {weight}% with a 2/1 serving split",
                    lambda weight=weight: rung(namespace, weight),
                )
                pod = candidate_pod(namespace)
                if candidate and candidate["metadata"]["uid"] != pod["metadata"]["uid"]:
                    raise RuntimeError("The candidate Pod changed between rungs")
                candidate = pod
                sample = measure_route(namespace, envoy, port, weight, str(weight))
                current = rung(namespace, weight)
                if (
                    not current
                    or current["gateway"]["routeGeneration"] != state["gateway"]["routeGeneration"]
                ):
                    raise RuntimeError("Gateway generation changed during the exposure sample")
                sample.update(
                    {
                        "routeGeneration": state["gateway"]["routeGeneration"],
                        "stableReady": 2,
                        "candidateReady": 1,
                        "candidatePodUID": pod["metadata"]["uid"],
                        "candidateRevision": state["revision"],
                    }
                )
                evidence["rungs"].append(sample)
                print(json.dumps(sample), flush=True)

            evidence["candidateImageID"] = engine(candidate)["imageID"]
            evidence["candidateBaselineP95Seconds"] = prometheus_p95(prom, "canary")
            regressed = state["revision"]
            triggered = time.monotonic()
            evidence["fault"] = throttle(namespace, candidate)
            print("Candidate CPU limit applied at 75%; waiting for the Prometheus gate", flush=True)

            def rejection():
                status = get(namespace, "modeldeployment", MODEL)["status"]
                canary = status.get("canary", {})
                if canary.get("failedRevision") == regressed:
                    return next(
                        (
                            check
                            for check in canary.get("checks", [])
                            if check["name"] == "candidate-ttft-p95" and check["verdict"] == "Fail"
                        ),
                        None,
                    )
                if status["phase"] == "Paused":
                    raise RuntimeError("Canary reached manual approval before the latency check failed")
                return None

            evidence["failedCheck"] = wait_for(
                "Prometheus to reject the regressed revision", rejection, timeout=100
            )
            evidence["secondsFromResizeToRejection"] = round(time.monotonic() - triggered, 2)

            def settled():
                status = get(namespace, "modeldeployment", MODEL)["status"]
                canary = status.get("canary", {})
                gateway = canary.get("gateway", {})
                if (
                    status["phase"] == "Available"
                    and status["lastGoodRevision"] == stable
                    and canary.get("failedRevision") == regressed
                    and gateway.get("routeReady")
                    and not gateway.get("stage")
                    and gateway.get("weight", 0) == 0
                    and gateway.get("primaryReadyReplicas") == 3
                ):
                    return status
                return None

            final = wait_for("complete rollback and acknowledged stable route", settled)
            wait_for(
                "candidate Pod deletion",
                lambda: not get(namespace, "pods", "-l", f"{PODS},llmcp.io/variant=canary")["items"],
            )
            primary = get(namespace, "deployment", f"{MODEL}-primary")
            if primary["spec"]["template"]["metadata"]["labels"]["llmcp.io/revision"] != stable:
                raise RuntimeError("Recovered Pods are not running the recorded stable revision")
            event = wait_for(
                "CanaryRolledBack audit Event",
                lambda: next(
                    (
                        event
                        for event in get(namespace, "events")["items"]
                        if event["involvedObject"]["uid"] == initial["metadata"]["uid"]
                        and event["reason"] == "CanaryRolledBack"
                    ),
                    None,
                ),
            )
            evidence["rollback"] = {
                "failedRevision": regressed,
                "restoredRevision": stable,
                "phase": final["phase"],
                "primaryReady": final["canary"]["gateway"]["primaryReadyReplicas"],
                "candidatePods": 0,
                "eventReason": event["reason"],
                "eventMessage": event["message"],
            }
            evidence["recovery"] = measure_route(namespace, envoy, port, 0, "recovery")
            evidence["recoveryChat"] = completed_chat(port)
        finally:
            stop.set()
    samples = [sample for worker in traffic for sample in worker.result()]
    evidence["chatTraffic"] = {
        "requests": len(samples),
        "completedStreams": sum(sample["done"] for sample in samples),
        "httpErrors": sum(sample["status"] != 200 for sample in samples),
    }
    print(json.dumps({"failedCheck": evidence["failedCheck"], "recovery": evidence["recovery"]}), flush=True)


def main():
    cli = argparse.ArgumentParser(description=__doc__)
    cli.add_argument("--context", required=True)
    cli.add_argument("--output", type=Path, required=True)
    args = cli.parse_args()
    if not args.context.startswith("kind-llmcp-gateway-cpu-"):
        cli.error("use a dedicated kind-llmcp-gateway-cpu-* cluster")
    cluster = ["kubectl", "--context", args.context]
    nodes = get(cluster, "nodes")["items"]
    prefix = f"kind://docker/{args.context.removeprefix('kind-')}/"
    if not nodes or any(not node["spec"].get("providerID", "").startswith(prefix) for node in nodes):
        cli.error("the context must point to the named Docker-backed Kind cluster")
    namespace = [*cluster, "-n", NAMESPACE]
    envoy = [*cluster, "-n", "envoy-gateway-system"]
    (service,) = get(envoy, "service", "-l", PROXY)["items"]
    info = nodes[0]["status"]["nodeInfo"]
    evidence = {
        "kubernetes": info["kubeletVersion"],
        "architecture": info["architecture"],
        "nodeCount": len(nodes),
    }
    try:
        with forward(envoy, service["metadata"]["name"], 80) as port, forward(
            namespace, "cpu-canary-prometheus", 9090
        ) as prom:
            run(namespace, envoy, port, prom, evidence)
    finally:
        args.output.write_text(json.dumps(evidence, indent=2) + "\n")


if __name__ == "__main__":
    main()
