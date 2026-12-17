#!/usr/bin/env bash
# Exercise Linux file publication and the mTLS path without a daemon socket
# inside the container, a real workspace, or access to an external network.
set -euo pipefail
cd "$(dirname "$0")/.."
image=supabase/postgres:17.6.1.136
arch=$(docker image inspect --format '{{.Architecture}}' "$image")
case "$arch" in
  amd64|arm64) ;;
  *) echo "Unsupported local image architecture" >&2; exit 1 ;;
esac
work=$(mktemp -d)
trap 'rm -f "$work/hastage" "$work/hatruststore" "$work/haworkspace" "$work/httpapi"; rmdir "$work"' EXIT
export GOOS=linux GOARCH="$arch" CGO_ENABLED=0
go test -c -o "$work/hastage" ./internal/hastage
go test -c -o "$work/hatruststore" ./internal/hatruststore
go test -c -o "$work/haworkspace" ./internal/haworkspace
go test -c -tags=integration -o "$work/httpapi" ./apps/manager/internal/httpapi
docker run --rm --pull=never --network none --user 10001:10001 --read-only \
  --cap-drop ALL --security-opt no-new-privileges --memory=768m \
  --tmpfs /tmp:rw,nosuid,nodev,size=256m \
  --label io.supabase-installer.ha-test=stage-acceptance \
  -w /src/apps/manager/internal/httpapi \
  -v "$work/hastage:/tests/hastage:ro" -v "$work/httpapi:/tests/httpapi:ro" \
  -v "$work/haworkspace:/tests/haworkspace:ro" \
  -v "$work/hatruststore:/tests/hatruststore:ro" \
  -v "$PWD/internal/templates/self-hosted-v0.8.0:/src/internal/templates/self-hosted-v0.8.0:ro" \
  -v "$PWD/docs/examples/node-standalone.json:/src/docs/examples/node-standalone.json:ro" \
  --entrypoint /bin/sh "$image" -ec '
    /tests/hastage -test.count=2 -test.timeout=30s
    /tests/haworkspace -test.count=2 -test.timeout=30s
    /tests/hatruststore -test.count=2 -test.timeout=30s
    /tests/httpapi -test.run "^Test(RemoteProjectRouting|StageBootstrapFixture|AllocatedBootstrapFixture)$" -test.timeout=60s
  '
