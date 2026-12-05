"""Deterministic test engine and external evaluator for the PR-14a Kind test."""

import argparse
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import sys
import time
from urllib.request import Request, urlopen

DATASET_VERSION = "classification-v1"
EVALUATOR_VERSION = "exact-match-v1"
DATASET = json.loads(Path(__file__).with_name(f"{DATASET_VERSION}.json").read_text())
ANSWERS = {case["prompt"]: case["expected"]["priority"] for case in DATASET}


class FixtureHandler(BaseHTTPRequestHandler):
    def send_payload(self, payload, content_type):
        self.send_response(200)
        self.send_header("Content-Type", content_type)
        self.send_header("Content-Length", str(len(payload)))
        self.end_headers()
        self.wfile.write(payload)

    def send_json(self, value):
        self.send_payload(json.dumps(value).encode(), "application/json")

    def do_GET(self):
        if self.path == "/health":
            self.send_json({"status": "ok"})
        elif self.path == "/v1/models":
            self.send_json({"data": [{"id": "ticket-classifier"}]})
        elif self.path == "/metrics" and (metrics := Path("/evidence/result.prom")).is_file():
            self.send_payload(metrics.read_bytes(), "text/plain; version=0.0.4; charset=utf-8")
        else:
            self.send_error(404)

    def do_POST(self):
        if self.path != "/v1/chat/completions":
            self.send_error(404)
            return
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        delay = int(os.environ.get("LLMCP_QUALITY_DELAY_MS", "0"))
        if delay:
            time.sleep(delay / 1000)
        priority = ANSWERS.get(body["messages"][0]["content"], "routine")
        if os.environ.get("LLMCP_QUALITY_WRONG") == "true":
            priority = "routine" if priority == "urgent" else "urgent"
        self.send_json({
            "model": "ticket-classifier",
            "choices": [{"message": {"role": "assistant", "content": json.dumps({"priority": priority})}}],
            "usage": {"prompt_tokens": 20, "completion_tokens": 6, "total_tokens": 26},
        })

    def log_message(self, *_args):
        pass


def score_case(endpoint, case):
    request = Request(
        f"{endpoint}/v1/chat/completions",
        data=json.dumps({
            "model": "ticket-classifier",
            "messages": [{"role": "user", "content": case["prompt"]}],
        }).encode(),
        headers={"Content-Type": "application/json"},
    )
    with urlopen(request, timeout=5) as response:
        payload = json.load(response)
        status = response.status
    actual = json.loads(payload["choices"][0]["message"]["content"])
    return {
        "id": case["id"],
        "httpStatus": status,
        "expected": case["expected"],
        "actual": actual,
        "correct": status == 200 and actual == case["expected"],
    }


def evaluate(args):
    cases = [score_case(args.endpoint, case) for case in DATASET]
    report = {
        "datasetVersion": DATASET_VERSION,
        "evaluatorVersion": EVALUATOR_VERSION,
        "sampleCount": len(cases),
        "score": sum(case["correct"] for case in cases) / len(cases),
        "completedTimestamp": int(time.time()),
        "cases": cases,
    }
    if args.metrics is not None:
        identity = {
            "namespace": args.namespace,
            "model_deployment": args.model_deployment,
            "candidate_revision": args.revision,
            "evaluation_run": args.run,
            "dataset_version": DATASET_VERSION,
            "evaluator_version": EVALUATOR_VERSION,
        }
        if not all(identity.values()):
            raise SystemExit("metrics require complete candidate identity")
        metrics = {
            "llmcp_evaluation_samples": report["sampleCount"],
            "llmcp_evaluation_score": report["score"],
            "llmcp_evaluation_completed_timestamp_seconds": report["completedTimestamp"],
        }
        labels = ",".join(f"{name}={json.dumps(value)}" for name, value in identity.items())
        args.metrics.write_text("".join(f"# TYPE {name} gauge\n{name}{{{labels}}} {value}\n" for name, value in metrics.items()))
        report["identity"] = identity
    print(json.dumps(report, indent=2))


def main():
    parser = argparse.ArgumentParser()
    if sys.argv[1:2] == ["evaluate"]:
        parser.add_argument("--endpoint", required=True)
        parser.add_argument("--namespace")
        parser.add_argument("--model-deployment")
        parser.add_argument("--revision")
        parser.add_argument("--run")
        parser.add_argument("--metrics", type=Path)
        evaluate(parser.parse_args(sys.argv[2:]))
    else:
        # Ignore the other serving flags emitted by the llama.cpp profile.
        parser.add_argument("--port", type=int, default=8000)
        options, _ = parser.parse_known_args()
        ThreadingHTTPServer(("0.0.0.0", options.port), FixtureHandler).serve_forever()


if __name__ == "__main__":
    main()
