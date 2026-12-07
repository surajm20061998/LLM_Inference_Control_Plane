#!/bin/sh
# Isolated NFSv4 fixture. Each client must be a Kind node IP on the Docker network.
set -eu
test "$#" -ge 2

mkdir -p /srv/llmcp/weights /srv/llmcp/cache /srv/llmcp/dataset
chown 65532:65532 /srv/llmcp/cache
# Kubelet must resolve the serving container's subPath under root squashing.
chmod 0755 /srv/llmcp/cache

printf '/srv/llmcp' >/etc/exports
for address in "$@"; do
  printf ' %s/32(rw,sync,root_squash,no_subtree_check,fsid=0)' "$address" >>/etc/exports
done
printf '\n' >>/etc/exports

if ! mountpoint -q /proc/fs/nfsd; then
  mount -t nfsd nfsd /proc/fs/nfsd
fi
rpcbind -w
exportfs -ra
rpc.nfsd --no-nfs-version 3 --nfs-version 4 4
exec rpc.mountd --foreground --no-nfs-version 3
