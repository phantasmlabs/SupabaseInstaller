#!/usr/bin/env bash
# Source-tree launcher. No Docker daemon or existing Supabase instance required.
set -euo pipefail
umask 077
cd "$(dirname "$0")/.."
: "${SBI_OFFLINE_DIR:?Set SBI_OFFLINE_DIR to the trusted V3 amd64 bundle directory}"
: "${SBI_BUNDLE_DIGEST:?Set SBI_BUNDLE_DIGEST to the approved bundle digest}"
state="${SBI_CONSOLE_HOME:-$HOME/.sbi/aliyun}"
mkdir -p "$state"
state=$(cd "$state" && pwd -P)
npm run build --workspace apps/web
go build -o "$state/manager-server" ./apps/manager/cmd/manager
exec python3 -I -B scripts/k3s/aliyun_console.py --state "$state" --socket "$state/control.sock" \
  --manager "$state/manager-server" --web apps/web/dist --bundle "$SBI_OFFLINE_DIR" --digest "$SBI_BUNDLE_DIGEST" "$@"
