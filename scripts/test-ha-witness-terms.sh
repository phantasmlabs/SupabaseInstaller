#!/usr/bin/env bash
# Offline arm64 fixture. All keys, holds and enrolled state are disposable.
set -euo pipefail
cd "$(dirname "$0")/.."
umask 077
apk="${HA_ETCD_VACANCY_APK:-${HA_CACHE:?set HA_CACHE}/etcd-3.6.10-r1.apk}"
tmp=$(mktemp -d)
network="sbi-witness-$(openssl rand -hex 12)"
trap 'rm -f "$tmp"/{terms,device,etcd}; rmdir "$tmp"' EXIT
test "$(shasum -a 256 "$apk" | cut -d' ' -f1)" = c2ebed4370960ed7f687d6b7a08dacfd65c69472a0e943cd32793e96115b7650
tar -xOf "$apk" usr/bin/etcd >"$tmp/etcd"
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go test -tags=integration -c -o "$tmp/terms" ./internal/hawitness
cat >"$tmp/device" <<'DEVICE'
#!/bin/bash
set -eu
q=$(cat)
nonce=${q#*'"Nonce":"'}
nonce=${nonce%%\"*}
target=${q#*'"Target":'}
target=${target%',"HoldID":'*}
timeline=${target#*'"Timeline":'}
timeline=${timeline%%[!0-9]*}
case "$1" in
  power-state)
    fenced=true
    if test -f /tmp/detached; then fenced=false; fi
    fields='"Off":true,"RestartBlocked":true,"VolumeFenced":'"$fenced" ;;
  final-wal) fields='"Timeline":'"$timeline"',"LSN":9007199254740993' ;;
  *) exit 1 ;;
esac
printf '{"Nonce":"%s","Result":{"Target":%s,"HoldID":"fixed-%s",%s}}' "$nonce" "$target" "$timeline" "$fields"
DEVICE
docker network create --internal "$network" >/dev/null
trap 'docker network rm "$network" >/dev/null; rm -f "$tmp"/{terms,device,etcd}; rmdir "$tmp"' EXIT
COPYFILE_DISABLE=1 tar -C "$tmp" -cf - terms device etcd | docker run --rm --pull=never -i --network "$network" \
  --entrypoint /bin/bash --user root public.ecr.aws/supabase/postgres:17.6.1.156 -ec '
  mkdir /opt/supabase-ha-management
  cd /opt/supabase-ha-management
  tar --no-same-owner -xf -
  chmod 0755 terms device etcd
  exec env HA_WITNESS_TERMS=1 gosu postgres ./terms -test.run="^TestWitnessTerms$" -test.v -test.timeout=50s'
