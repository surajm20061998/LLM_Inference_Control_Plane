"""Deterministic evaluator for the controller-owned Job test."""

import json
import os
from pathlib import Path
import time
from urllib.error import URLError
from urllib.request import urlopen

from fixture import score_case


def wait_for_candidate(endpoint):
    # The Job and Service are created together. Give discovery and endpoint
    # programming time to settle before submitting any scored requests.
    deadline = time.monotonic() + 15
    while True:
        try:
            with urlopen(f"{endpoint}/health", timeout=1):
                return
        except (URLError, TimeoutError) as error:
            if time.monotonic() >= deadline:
                raise SystemExit(f"Candidate Service did not become reachable: {error}") from error
            time.sleep(0.25)


def main():
    endpoint = os.environ["LLMCP_EVALUATION_ENDPOINT"].rstrip("/")
    dataset_dir = Path(os.environ["LLMCP_EVALUATION_DATASET_DIR"])
    dataset_version = os.environ["LLMCP_EVALUATION_DATASET_VERSION"]
    run = os.environ["LLMCP_EVALUATION_RUN_ID"]
    model = os.environ["LLMCP_EVALUATION_MODEL"]
    if model != "ticket-classifier" or dataset_version != "classification-v1":
        raise SystemExit("Unexpected fixture model or dataset")

    dataset = json.loads((dataset_dir / f"{dataset_version}.json").read_text())
    delay_path = dataset_dir / "fixture-delay-seconds"
    if delay_path.is_file():
        time.sleep(float(delay_path.read_text()))

    wait_for_candidate(endpoint)
    cases = [score_case(endpoint, case) for case in dataset]
    correct = sum(case["correct"] for case in cases)
    result = {
        "version": 1,
        "runID": run,
        "sampleCount": len(cases),
        "scores": {"accuracy": correct / len(cases)},
    }
    Path(os.environ["LLMCP_EVALUATION_RESULT_PATH"]).write_text(json.dumps(result))
    print(json.dumps({
        "samples": len(cases),
        "successfulHTTPResponses": sum(case["httpStatus"] == 200 for case in cases),
        "correctOutputs": correct,
        "serviceAccountTokenMounted": Path("/var/run/secrets/kubernetes.io/serviceaccount/token").exists(),
        "endpoint": endpoint,
    }))


if __name__ == "__main__":
    main()
