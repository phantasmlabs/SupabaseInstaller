#!/usr/bin/env bash
# Isolated, single-engine acceptance only. No Manager or real project endpoint.
set -euo pipefail
umask 077
root="$(cd "$(dirname "$0")/.." && pwd)"
exec python3 -I -B "$root/scripts/ha-lab/accept.py" "$@"
