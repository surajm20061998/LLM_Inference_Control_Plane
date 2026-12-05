"""Send deterministic requests through the production Gateway."""

import argparse
from concurrent.futures import ThreadPoolExecutor
import http.client
import json


def sample(port, host, requests, workers):
    payload = json.dumps({
        "model": "ticket-classifier",
        "messages": [{
            "role": "user",
            "content": "Production account login is locked for the entire on-call team.",
        }],
    })

    def worker(index):
        client = http.client.HTTPConnection("127.0.0.1", port, timeout=15)
        try:
            count = 0
            for _ in range(index, requests, workers):
                client.request("POST", "/v1/chat/completions", body=payload, headers={
                    "Host": host, "Content-Type": "application/json",
                })
                reply = client.getresponse()
                body = json.loads(reply.read())
                if reply.status != 200 or json.loads(body["choices"][0]["message"]["content"]) != {"priority": "urgent"}:
                    raise RuntimeError("client response differed from the deterministic primary answer")
                count += 1
            return count
        finally:
            client.close()

    with ThreadPoolExecutor(max_workers=workers) as pool:
        return sum(pool.map(worker, range(workers)))


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("port", type=int)
    parser.add_argument("host")
    parser.add_argument("requests", type=int)
    parser.add_argument("--workers", type=int, default=1)
    args = parser.parse_args()
    print(sample(args.port, args.host, args.requests, args.workers))
