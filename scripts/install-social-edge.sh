#!/usr/bin/env bash
# Deploy separately on a host attached to this server's HA network.
set -euo pipefail
cd "$(dirname "$0")/.."
suffix=""
if [[ ${1:-} == --peer ]]; then suffix="-peer"; shift; fi
file=${1:?provide the dedicated edge env file}
[[ $# == 1 || ( $# == 2 && $2 == --check ) ]] || { echo "usage: $0 [--peer] ENV_FILE [--check]" >&2; exit 2; }
compose=(docker compose --env-file "$file" -f deploy/docker-compose.social-edge.yml)
build=(--build)
if [[ -n ${SOCIAL_OFFLINE_TAG:-} ]]; then
  [[ $SOCIAL_OFFLINE_TAG =~ ^[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,127}$ ]] || { echo 'Invalid offline tag' >&2; exit 2; }
  compose+=(-f deploy/docker-compose.social-edge-offline.yml)
  build=(--no-build --pull never)
  docker image inspect "supabase-social-edge:$SOCIAL_OFFLINE_TAG" >/dev/null
fi
# Validate the actual interpolated configuration without sourcing shell code.
"${compose[@]}" config --format json | python3 -I -c '
import ipaddress, json, os, re, subprocess, sys
c=json.load(sys.stdin)
s=c["services"]["social-edge"]
e=s["environment"]
net=c["networks"]["private"]["name"]
n,=json.loads(subprocess.check_output(["docker","network","inspect","--",net]))
def check(ok, message):
    if not ok:
        raise SystemExit(message)
check(n["Internal"] and n["Name"]==net and (n["Driver"]=="bridge" or (n["Driver"]=="overlay" and n["Attachable"])), "expected an internal HA network")
check(re.fullmatch("[a-f0-9]{32}",e["HA_SOCIAL_SERVER_ID"]), "invalid server ID")
for key in ("BIND_IP","MANAGER_IP"):
    ip=ipaddress.IPv4Address(e[key])
    check(any(ip in ipaddress.IPv4Network(r) for r in ("10.0.0.0/8","172.16.0.0/12","192.168.0.0/16")), "expected private IPv4")
check(ipaddress.IPv4Address(e["LOGIN_IP"]).is_global and not ipaddress.IPv4Address(e["LOGIN_IP"]).is_multicast, "expected public IPv4")
for k in ("SOCIAL_GATEWAY_ORIGIN","HA_SOCIAL_ADMIN_ORIGIN"):
    check(re.fullmatch(r"https://([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}",e[k]),"invalid HTTPS origin")
check(e["SOCIAL_GATEWAY_ORIGIN"]!=e["HA_SOCIAL_ADMIN_ORIGIN"],"dedicated admin origin required")
folder=s["volumes"][0]["source"]
check(all(os.path.isfile(os.path.join(folder,k)) for k in ("server.crt","server.key")), "missing TLS files")
cert=os.path.join(folder,"server.crt")
key=os.path.join(folder,"server.key")
subprocess.run(["openssl","x509","-in",cert,"-noout","-checkend","0"],check=True,stdout=subprocess.DEVNULL)
name=subprocess.check_output(["openssl","x509","-in",cert,"-noout","-checkhost",e["HA_SOCIAL_ADMIN_ORIGIN"][8:]])
check(b"does match certificate" in name,"admin certificate hostname mismatch")
check(subprocess.check_output(["openssl","x509","-in",cert,"-noout","-pubkey"])==subprocess.check_output(["openssl","pkey","-in",key,"-passin","pass:","-pubout"]),"certificate key mismatch")
'
if [[ ${2:-} == --check ]]; then
  echo "Social edge network and configuration checked"
  exit 0
fi
id=$("${compose[@]}" config --format json | python3 -I -c 'import json,sys;print(json.load(sys.stdin)["services"]["social-edge"]["environment"]["HA_SOCIAL_SERVER_ID"])')
"${compose[@]}" -p "social-edge-$id$suffix" up "${build[@]}" -d --wait --wait-timeout 60
