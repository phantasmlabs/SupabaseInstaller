#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
umask 077
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
GOOS=linux CGO_ENABLED=0 go test -tags=integration -c -o "$tmp/wire" ./internal/hawitness
cat >"$tmp/device" <<'DEVICE'
#!/bin/bash
set -eu
q=$(cat)
nonce=${q#*'"Nonce":"'}
nonce=${nonce%%\"*}
target=${q#*'"Target":'}
target=${target%',"HoldID":'*}
case $1 in
  power-state) fields='"Off":true,"RestartBlocked":true,"VolumeFenced":true' ;;
  final-wal) fields='"Timeline":2,"LSN":9007199254740993' ;;
  *) exit 1 ;;
esac
printf '{"Nonce":"%s","Result":{"Target":%s,"HoldID":"hold1",%s}}' "$nonce" "$target" "$fields"
DEVICE
COPYFILE_DISABLE=1 tar -C "$tmp" -cf - wire device | docker run --rm --pull=never -i --network none \
  --entrypoint /bin/bash --user root public.ecr.aws/supabase/postgres:17.6.1.156 -ec '
  mkdir /opt/supabase-ha-management
  cd /opt/supabase-ha-management
  tar --no-same-owner -xf -
  chmod 0755 wire device
  exec env HA_MANAGEMENT_WIRE_CHILD=1 gosu postgres ./wire -test.run="^TestManagementWire$" -test.v -test.timeout=15s'
