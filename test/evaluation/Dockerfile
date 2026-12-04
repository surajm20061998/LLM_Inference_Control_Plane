FROM python:3.12-alpine@sha256:c5ba3deef00c7758561a0f03c26f44f10589263d40e732b8748e0d1f38f6dd89
WORKDIR /fixture
COPY quality/fixture.py quality/classification-v1.json evaluation/evaluator.py ./
USER 65532:65532
ENTRYPOINT ["python3", "-u", "/fixture/evaluator.py"]
