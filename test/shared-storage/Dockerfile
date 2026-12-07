FROM debian:bookworm-slim

RUN apt-get update \
    && apt-get install -y --no-install-recommends nfs-kernel-server \
    && rm -rf /var/lib/apt/lists/*

COPY serve-nfs.sh /usr/local/bin/serve-nfs
ENTRYPOINT ["/bin/sh", "/usr/local/bin/serve-nfs"]
