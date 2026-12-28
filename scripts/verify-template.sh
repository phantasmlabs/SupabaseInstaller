#!/bin/sh
set -eu
if [ "$#" -eq 2 ]; then
  export SBI_TEMPLATE_SNAPSHOT="$1" SBI_TEMPLATE_SHA256="$2"
elif [ "$#" -ne 0 ]; then
  echo "usage: $0 [snapshot-directory trusted-sha256]" >&2
  exit 2
fi
: "${SBI_TEMPLATE_SNAPSHOT:?select an official snapshot directory}"
: "${SBI_TEMPLATE_SHA256:?supply the trusted snapshot digest}"
case "$SBI_TEMPLATE_SNAPSHOT" in
  /*) ;;
  *) SBI_TEMPLATE_SNAPSHOT="$PWD/$SBI_TEMPLATE_SNAPSHOT" ;;
esac
export SBI_TEMPLATE_SNAPSHOT
cd "$(dirname "$0")/.."
exec go run ./apps/provisioner/cmd/official-template
