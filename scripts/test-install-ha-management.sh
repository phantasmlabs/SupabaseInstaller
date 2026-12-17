#!/usr/bin/env bash
# Exercise installation without host mounts, hardware, network, or systemd.
set -euo pipefail
cd "$(dirname "$0")"
if [[ ${1:-} != inner ]]; then
  files=(install-ha-management.sh test-install-ha-management.sh)
  if [[ ${1:-} == --binary ]]; then
    umask 077
    tmp=$(mktemp -d)
    trap 'rm -rf "$tmp"' EXIT
    GOOS=linux CGO_ENABLED=0 go build -o "$tmp/real-server" ../apps/provisioner/cmd/ha-management
    mkdir "$tmp/real-config"
    (
      cd "$tmp/real-config"
      openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 3 -subj /CN=ca \
        -keyout ../ca.key -out management-client-ca.crt -addext basicConstraints=critical,CA:TRUE
      openssl req -new -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -subj /CN=localhost \
        -keyout management-server.key -out ../server.csr
      printf 'basicConstraints=CA:FALSE\nextendedKeyUsage=serverAuth\nsubjectAltName=DNS:localhost\n' >../extensions
      openssl x509 -req -in ../server.csr -CA management-client-ca.crt -CAkey ../ca.key -set_serial 1 \
        -days 2 -extfile ../extensions -out management-server.crt
      expiry=$(python3 -c 'from datetime import datetime, timezone, timedelta; print((datetime.now(timezone.utc)+timedelta(hours=2)).strftime("%Y-%m-%dT%H:%M:%SZ"))')
      cat >management.json <<CONFIG
{"address":"127.0.0.1:18443","expiresAt":"$expiry","clientSHA256":"$(printf 'b%.0s' {1..64})",
 "target":{"Host":"fixture","Volume":"fixture-vol","Previous":{"Scope":"sbi-ha-$(printf 'a%.0s' {1..32})","SystemID":"123","Seat":"A","Cluster":1,"Revision":2,"Lease":3,"Timeline":1}}}
CONFIG
    )
    go run ./testdata/management-next.go "$tmp"
    files+=(-C "$tmp" real-server real-config grant.json plan.json witness.json)
  fi
  COPYFILE_DISABLE=1 tar -cf - "${files[@]}" | docker run --rm -i \
    --pull=never --network none --user root --entrypoint /bin/bash "${MANAGEMENT_INSTALL_TEST_IMAGE:-envoyproxy/envoy:v1.39.6}" \
    -c 'cd /tmp && tar --no-same-owner -xf - && bash test-install-ha-management.sh inner'
  exit 0
fi
[[ -f /.dockerenv && $PWD == /tmp ]]
name=supabase-ha-management
unit=/etc/systemd/system/$name.service
base=/opt/$name
mkdir -p /etc/systemd/system /usr/local/bin
cat >/usr/local/bin/systemctl <<'FAKE'
#!/bin/bash
set -eu
echo "$*" >>/tmp/calls
unit=/etc/systemd/system/supabase-ha-management.service
case "$1" in
  start)
    for field in Type=notify User=supabase-ha-management NoNewPrivileges=yes CapabilityBoundingSet= ProtectSystem=strict PrivateDevices=yes; do
      grep -Fxq "$field" "$unit"
    done
    [[ ! -e /tmp/fail ]]
    read -ra args <<<"$(sed -n 's/^ExecStart=//p' "$unit")"
    if [[ -f /tmp/real-mode ]]; then
      runuser -u supabase-ha-management -- /bin/bash -ec '
        "$@" &
        pid=$!
        for i in {1..50}; do
          if (: >/dev/tcp/127.0.0.1/18443) 2>/dev/null; then
            kill -TERM "$pid"
            wait "$pid"
            exit 0
          fi
          sleep 0.1
        done
        kill "$pid" || true
        exit 1
      ' _ "${args[@]}"
    else
      runuser -u supabase-ha-management -- "${args[@]}"
    fi
    touch /tmp/started ;;
  disable) [[ $2 == --now ]]; rm -f /tmp/started ;;
  is-active|enable) [[ -f /tmp/started ]] ;;
  daemon-reload) ;;
  *) exit 1 ;;
esac
FAKE
cat >server <<'FAKE'
#!/bin/bash
set -eu
[[ $(id -un) == supabase-ha-management && $# == 3 && $2 == --config-dir ]]
[[ ! -w /opt/supabase-ha-management/device && -x /opt/supabase-ha-management/device ]]
[[ $(stat -c %u:%a "$3") == "$UID:700" ]]
for file in "$3"/*; do [[ $(stat -c %u:%a "$file") == "$UID:600" ]]; done
case "$1" in
  prepare-next-term)
    [[ $(cat) == '{"handoff":{"grant":1},"plan":{"id":2},"witness":{"lease":9007199254740993}}' ]]
    [[ $(<"$3/management.json") == ha-management-v1-ready ]]
    echo '{"lease":9007199254740993}' ;;
  check)
    if [[ $(<"$3/management.json") == '{"lease":9007199254740993}' ]]; then
      [[ ! -f /tmp/preflight-fail ]]
      echo ha-management-v1-ready
    else
      cat "$3/management.json"
    fi ;;
  serve) [[ -r $3/management-server.key ]] ;;
  *) exit 1 ;;
esac
FAKE
chmod +x server /usr/local/bin/systemctl
umask 077
mkdir enrollment
echo ha-management-v1-ready >enrollment/management.json
touch enrollment/{management-server.crt,management-server.key,management-client-ca.crt}
installer=(bash install-ha-management.sh)
deploy=("${installer[@]}" install --config-dir /tmp/enrollment --binary /tmp/server)
deny() { if "$@" >/dev/null 2>&1; then echo "unexpected success: $*" >&2; exit 1; fi; }
deny "${installer[@]}" prepare --binary file
"${installer[@]}" prepare
"${installer[@]}" prepare
deny "${deploy[@]}"
install -m 0755 /bin/false "$base/device"
echo unmanaged >"$unit"
deny "${deploy[@]}"
unlink "$unit"
"${deploy[@]}"
mkdir "$base/release.external"
cp "$unit" previous
cp calls first
printf '%s' '{"grant":1}' >grant
printf '%s' '{"id":2}' >plan
printf '%s' '{"lease":9007199254740993}' >witness
inputs=(--ha-handoff /tmp/grant --plan /tmp/plan --witness /tmp/witness)
propose=("${installer[@]}" prepare-next-term "${inputs[@]}")
activate=("${installer[@]}" activate-next-term "${inputs[@]}")
confirm=--confirm-writer-recovered
deny "${propose[@]}" "$confirm"
deny "${activate[@]}"
deny "${activate[@]}" "$confirm" "$confirm"
deny "${activate[@]}" "$confirm" --ha-output-dir /tmp/proposals
deny "${propose[@]}" --plan /tmp/plan
deny "${propose[@]}" --ha-output-dir /tmp/unsafe
mkdir proposals
"${propose[@]}" --ha-output-dir /tmp/proposals/next
[[ $(stat -c %u:%a proposals/next) == 0:700 && $(stat -c %u:%a proposals/next/management.json) == 0:600 ]]
[[ $(<proposals/next/management.json) == '{"lease":9007199254740993}' ]]
[[ $("${propose[@]}") == "$(<proposals/next/management.json)" ]]
deny "${propose[@]}" --ha-output-dir /tmp/proposals/next
for file in grant plan witness; do
  chmod 0644 "$file"
  deny "${activate[@]}" "$confirm"
  chmod 0600 "$file"
  ln "$file" duplicate
  deny "${propose[@]}"
  unlink duplicate
done
touch preflight-fail
deny "${activate[@]}" "$confirm"
unlink preflight-fail
[[ "$(<calls)" == "$(<first)" && "$(<"$unit")" == "$(<previous)" && -f started ]]
"${activate[@]}" "$confirm"
[[ "$(<"$unit")" != "$(<previous)" && -f started ]]
cp "$unit" previous
cp calls first
deny "${activate[@]}" "$confirm"
echo wrong-version >enrollment/management.json
deny "${deploy[@]}"
echo ha-management-v1-ready >enrollment/management.json
chmod 0644 enrollment/management-server.key
deny "${deploy[@]}"
chmod 0600 enrollment/management-server.key
ln enrollment/management.json copy
deny "${deploy[@]}"
unlink copy
ln -s enrollment linked
deny "${installer[@]}" install --config-dir /tmp/linked --binary /tmp/server
touch enrollment/.extra
deny "${deploy[@]}"
unlink enrollment/.extra
chmod 0775 "$base/device"
deny "${deploy[@]}"
chmod 0755 "$base/device"
[[ "$(<calls)" == "$(<first)" && "$(<"$unit")" == "$(<previous)" && -f started ]]
"${deploy[@]}"
[[ -d $base/release.external && "$(<"$unit")" != "$(<previous)" && -f started ]]
touch fail
deny "${deploy[@]}"
[[ ! -e started ]]
unlink fail
"${deploy[@]}"
"${installer[@]}" stop
[[ ! -e started && -x $base/device ]]
if [[ -f real-server ]]; then
  touch real-mode
  "${installer[@]}" install --config-dir /tmp/real-config --binary /tmp/real-server
  [[ -f started ]]
  real_inputs=(--ha-handoff /tmp/grant.json --plan /tmp/plan.json --witness /tmp/witness.json)
  "${installer[@]}" prepare-next-term "${real_inputs[@]}" --ha-output-dir /tmp/proposals/real
  grep -q '"Lease":9007199254740993' proposals/real/management.json
  cp calls before-activation
  cp witness.json original-witness
  sed -i 's/fixture-vol-b/other-volume/' witness.json
  deny "${installer[@]}" activate-next-term "${real_inputs[@]}" "$confirm"
  [[ -f started && "$(<calls)" == "$(<before-activation)" ]]
  mv original-witness witness.json
  "${installer[@]}" activate-next-term "${real_inputs[@]}" "$confirm"
  release=$(sed -n 's|^ExecStart=\([^ ]*\)/ha-management .*|\1|p' "$unit")
  [[ -f started && $(<"$release/config/management.json") == "$(<proposals/real/management.json)" ]]
  cp calls switched
  deny "${installer[@]}" activate-next-term "${real_inputs[@]}" "$confirm"
  [[ -f started && "$(<calls)" == "$(<switched)" ]]
  "${installer[@]}" stop
  echo 'Linux management server check and serve passed'
fi
echo 'Management installer smoke passed'
