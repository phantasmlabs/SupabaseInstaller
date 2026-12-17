#!/usr/bin/env bash
# Run only on first boot of a dedicated ESS worker image, after cloud-init
# has populated its local identity. Never bake the resulting name into an image.
set -euo pipefail
id=$(cat /var/lib/cloud/data/instance-id)
[[ "$id" =~ ^i-[a-z0-9]{1,62}$ ]] || { echo "missing ECS identity" >&2; exit 1; }
digest=$(printf '%s' "$id" | sha256sum)
name="sbi-${digest:0:16}"
[[ $(hostname) != "$name" ]] || exit 0
[[ ! -e /var/lib/rancher/k3s && ! -e /etc/rancher/k3s ]] || { echo "refusing to rename existing node" >&2; exit 1; }
hostnamectl set-hostname "$name"
