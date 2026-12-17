#!/usr/bin/env bash
# All writes stay inside an isolated Ubuntu container. No host mounts or systemd.
set -euo pipefail
cd "$(dirname "$0")"
if [[ ${1:-} != inner ]]; then
  COPYFILE_DISABLE=1 tar -cf - install-ha-witness.sh test-install-ha-witness.sh | docker run --rm -i \
  --network none --user root --entrypoint /bin/bash "${WITNESS_INSTALL_TEST_IMAGE:-envoyproxy/envoy:v1.39.6}" \
  -c 'cd /tmp && tar -xf - && bash test-install-ha-witness.sh inner'
  exit 0
fi
[[ -f /.dockerenv && $PWD == /tmp ]]
name=supabase-ha-witness
unit=/etc/systemd/system/$name.service
state=/var/lib/$name
mkdir -p /etc/systemd/system /usr/local/bin
cat >/usr/local/bin/systemctl <<'FAKE'
#!/bin/bash
set -eu
echo "$*" >>/tmp/calls
unit=/etc/systemd/system/supabase-ha-witness.service
case "$1" in
  start)
    grep -qx 'Type=notify' "$unit"
    grep -qx 'User=supabase-ha-witness' "$unit"
    [[ ! -e /tmp/fail ]]
    read -ra args <<<"$(sed -n 's/^ExecStart=//p' "$unit")"
    runuser -u supabase-ha-witness -- "${args[@]}"
    touch /tmp/started ;;
  disable) [[ $2 == --now ]]; rm -f /tmp/started ;;
  is-active|enable) [[ -f /tmp/started ]] ;;
  daemon-reload) ;;
  *) exit 1 ;;
esac
FAKE
cat >witness <<'FAKE'
#!/bin/bash
set -eu
[[ $(id -un) == supabase-ha-witness && $2 == --config-dir && $4 == --state-dir ]]
[[ -r /opt/supabase-ha-witness && -r "${3%/*}" ]]
[[ $(stat -c %u:%a "$3") == "$UID:700" && $(stat -c %u:%a "$5") == "$UID:700" ]]
[[ $(stat -c %u:%a "$3/witness.json") == "$UID:600" ]]
case "$1" in
  check)
    if [[ $(<"$3/witness.json") == '{"target":{"Previous":{"Lease":9007199254740993}}}' ]]; then
      [[ ! -e /tmp/preflight-fail && $(<"$3/witness.key") == old-key ]]
      echo ha-witness-v1-ready
    else
      cat "$3/witness.json"
    fi ;;
  verify-next-term)
    [[ $(<"$3/witness.json") == ha-witness-v1-ready && $(<"$3/management-client.crt") == old-key ]]
    [[ $(cat) == '{"handoff":{"Proof":{"LSN":9007199254740993}},"plan":{"seat":"B"},"management":{"Lease":9007199254740993}}' ]]
    echo '{"target":{"Previous":{"Lease":9007199254740993}}}' ;;
  prepare-next-term)
    [[ $(<"$3/witness.json") == ha-witness-v1-ready ]]
    echo '{"target":{"Previous":{"Lease":9007199254740993}}}'
    [[ $(cat) == '{"handoff":{"Proof":{"LSN":9007199254740993}},"plan":{"seat":"B"}}' ]] ;;
  serve) echo started >>"$5/history" ;;
  *) exit 1 ;;
esac
FAKE
chmod +x witness /usr/local/bin/systemctl
umask 077
mkdir enrollment
for file in witness.key {management,dcs}-client.{key,crt} {management,dcs}-server-ca.crt fence-server.{key,crt} fence-client-ca.crt; do
  echo old-key >"enrollment/$file"
done
echo ha-witness-v1-ready > enrollment/witness.json
deploy=(bash install-ha-witness.sh install --config-dir /tmp/enrollment --binary /tmp/witness)
deny() { if "$@" >/dev/null 2>&1; then echo 'expected failure' >&2; exit 1; fi; }
next=(bash install-ha-witness.sh prepare-next-term --ha-handoff /tmp/grant --plan /tmp/plan)
deny "${next[@]}"
[[ ! -e /opt/$name && ! -e $state ]]
"${deploy[@]}"
mkdir "/opt/$name/release.external"
cp "$unit" previous
cp calls first
printf '%s' '{"Proof":{"LSN":9007199254740993}}' > grant
printf '%s' '{"seat":"B"}' > plan
expected='{"target":{"Previous":{"Lease":9007199254740993}}}'
[[ $("${next[@]}") == "$expected" ]]
mkdir proposals
"${next[@]}" --ha-output-dir /tmp/proposals/next
[[ $(stat -c %u:%a proposals/next) == 0:700 && $(stat -c %u:%a proposals/next/witness.json) == 0:600 ]]
[[ $(<proposals/next/witness.json) == "$expected" ]]
deny "${next[@]}" --ha-output-dir /tmp/proposals/next
deny "${next[@]}" --ha-output-dir "$state/new"
deny "${next[@]}" --ha-output-dir "/opt/$name/new"
deny "${next[@]}" --plan /tmp/plan
deny "${next[@]}" --binary /tmp/witness
chmod 0644 plan
deny "${next[@]}"
chmod 0600 plan
ln grant other
deny "${next[@]}"
unlink other
mv grant signed
ln -s signed grant
deny "${next[@]}"
unlink grant
printf '{}' >grant
deny "${next[@]}" --ha-output-dir /tmp/proposals/rejected
if "${next[@]}" >response 2>/dev/null; then exit 1; fi
[[ ! -s response && ! -e proposals/rejected && ! -e "$state/new" && $(wc -l <"$state/history") == 1 ]]
mv signed grant
echo 'ExecStart=/tmp/witness' >>"$unit"
deny "${next[@]}"
cp previous "$unit"
echo wrong-version >enrollment/witness.json
deny "${deploy[@]}"
echo ha-witness-v1-ready >enrollment/witness.json
chmod 0644 enrollment/witness.json
deny "${deploy[@]}"
chmod 0600 enrollment/witness.json
ln -s witness.json enrollment/link
deny "${deploy[@]}"
unlink enrollment/link
activate=(bash install-ha-witness.sh activate-next-term --ha-handoff /tmp/grant --plan /tmp/plan --management /tmp/management)
printf '%s' '{"Lease":9007199254740993}' >management
deny "${activate[@]}"
activate+=(--confirm-writer-recovered)
deny "${activate[@]}" --confirm-writer-recovered
deny "${activate[@]}" --ha-output-dir /tmp/new
chmod 0644 management
deny "${activate[@]}"
chmod 0600 management
printf '%s' '{"Lease":9007199254740992}' >management
deny "${activate[@]}"
printf '%s' '{"Lease":9007199254740993}' >management
touch preflight-fail
deny "${activate[@]}"
unlink preflight-fail
[[ "$(<calls)" == "$(<first)" && "$(<"$unit")" == "$(<previous)" && -f started ]]
"${activate[@]}"
deny "${activate[@]}"
[[ -d /opt/$name/release.external && "$(<"$unit")" != "$(<previous)" && $(wc -l <"$state/history") == 2 ]]
touch fail
deny "${deploy[@]}"
[[ ! -e started && $(wc -l <"$state/history") == 2 ]]
unlink fail
"${deploy[@]}"
bash install-ha-witness.sh stop
[[ ! -e started && $(wc -l <"$state/history") == 3 ]]
mv "$state" "$state.old"
deny "${deploy[@]}"
[[ ! -e $state ]]
echo 'Independent witness installer smoke passed'
