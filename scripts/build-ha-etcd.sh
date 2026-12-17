#!/usr/bin/env bash
# Build offline from a trusted Linux etcd binary or the lab's verified arm64 APK.
set -euo pipefail
umask 077
repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
cd "$repo"
[[ $# -eq 1 && "$1" == /* && -f "$1" ]] || { echo 'usage: scripts/build-ha-etcd.sh /absolute/path/to/linux-etcd-or-lab-apk' >&2; exit 2; }
arch=$(docker version --format '{{.Server.Arch}}')
case "$arch" in arm64|amd64) ;; *) echo "unsupported Docker architecture" >&2; exit 1;; esac
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
if [[ $1 == *.apk ]]; then
  [[ "$arch" == arm64 ]] || { echo 'only arm64 APK is pinned' >&2; exit 1; }
  python3 - "$1" <<'PY'
import hashlib, json, pathlib, sys
data = pathlib.Path(sys.argv[1]).read_bytes()
lock = json.loads(pathlib.Path("scripts/ha-lab/deps-aarch64.json").read_text())
if not any(r['url'].endswith('/etcd-3.6.10-r1.apk') and hashlib.sha256(data).hexdigest()==r['sha256'] for r in lock):
    raise SystemExit("unexpected etcd APK digest")
PY
  tar -xOf "$1" usr/bin/etcd > "$work/etcd"
  cat > "$work/Dockerfile" <<'BUILD'
FROM public.ecr.aws/supabase/postgres:17.6.1.156 AS base
FROM scratch
COPY --from=base /lib/ld-musl-aarch64.so.1 /lib/ld-musl-aarch64.so.1
BUILD
else
  cp "$1" "$work/etcd"
  echo 'FROM scratch' > "$work/Dockerfile"
fi
CGO_ENABLED=0 GOARCH="$arch" GOOS=linux go build -o "$work/ha-dcs-check" ./apps/provisioner/cmd/ha-dcs-check
echo 'COPY --chmod=0755 etcd ha-dcs-check /usr/local/bin/' >> "$work/Dockerfile"
image=$(docker build --pull=false --network=none -q "$work")
[[ "$image" =~ ^sha256:[0-9a-f]{64}$ ]]
docker run --rm --pull=never --network=none --read-only --cap-drop=ALL --entrypoint /usr/local/bin/etcd "$image" --version | grep -q '^etcd Version: 3\.6\.10$'
echo "$image"
