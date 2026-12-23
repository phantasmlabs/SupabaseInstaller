#!/usr/bin/env bash
# Run only after independently verifying the outer release checksum.
set -euo pipefail
umask 022
export PATH=/usr/local/bin:/usr/sbin:/usr/bin:/bin
cd "$(dirname "$0")"
root=$(pwd -P)
if [[ "$root" != /opt/sbi ]]; then
  echo 'Extract the release in /opt/sbi before running install.sh.' >&2
  exit 2
fi
for arg in "$@"; do
  case "$arg" in
    --digest|--digest=*|--bundle|--bundle=*|--manager-binary|--manager-binary=*)
      echo 'The Manager and offline inputs are fixed by this release.' >&2
      exit 2 ;;
  esac
done
sha256sum --quiet --strict -c SHA256SUMS
exec bash "$root/scripts/install-supabase-node.sh" k3s standard \
  --bundle "$root/offline-amd64" --digest "$(cat digest)" \
  --manager-binary "$root/bin/manager" "$@"
