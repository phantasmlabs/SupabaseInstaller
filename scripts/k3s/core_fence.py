"""Retire the exact primary via a separately reachable node management channel."""
import hashlib
import json
import os
from pathlib import Path
import re
import stat
import subprocess

from compute import require
from elastic_pg import ROOT

RETIRE = r"""
set -eu
cd "$1"
test ! -e first
test ! -L owner
test ! -L data
test ! -L retired
if test -f owner; then
  test "$(cat owner)" = "$2"
  test ! -e retired
  test -s data/postmaster.pid
  crictl exec "$3" sh -ec '
    cd /store
    test "$(cat owner)" = "$1"
    test "$(head -1 data/postmaster.pid)" = 1
    test "$(LC_ALL=C pg_controldata data | awk "/Database system identifier/ {print \$NF}")" = "$2"
    test ! -e retired
    echo "$3" > retirement
    mv owner retired
    sync
  ' retire "$2" "$4" "$5"
fi
test ! -e owner
test "$(cat retired)" = "$2"
test "$(cat retirement)" = "$5"
if test -e data/postmaster.pid; then
  crictl exec "$3" sh -ec '
    test "$(cat /store/retirement)" = "$1"
    pg_ctl -D /store/data -m fast -w -t 30 stop
  ' stop "$5" >/dev/null 2>&1 || :
fi
for i in $(seq 1 30); do
  active=$(crictl ps --no-trunc --id "$3" -q)
  if test -z "$active" && test ! -e data/postmaster.pid && test ! -e owner; then
    sync
    echo "$5"
    exit 0
  fi
  sleep 1
done
exit 1
"""


def retire(transport, record, state):
    node = state["anchor"]
    owner = record["operation"]
    path = Path(state["path"])
    cid = state["armed"]["container"]
    system = state["armed"]["system"]
    root = ROOT/owner
    require(re.fullmatch("[a-f0-9]{32}",owner) and (path == root or
            (path.parent == root and re.fullmatch("[a-z0-9][a-z0-9-]{0,62}",path.name)))
            and re.fullmatch("[a-f0-9]{64}",cid) and system.isdigit(), "invalid retirement identity")
    identity = [record["cluster"], owner, state["generation"], state["uid"], node["uid"], cid, system]
    proof = hashlib.sha256(json.dumps(identity).encode()).hexdigest()
    response = transport(node, [str(path),owner,cid,system,proof], RETIRE.encode())
    require(response.strip() == proof.encode(), "missing independent retirement confirmation")
    return proof


def management(path):
    info = path.lstat()
    require(stat.S_ISREG(info.st_mode) and info.st_uid==os.geteuid() and not info.st_mode & 0o022,
            "trusted management mapping required")
    config = json.loads(path.read_text())
    def run(node, args, script):
        target = config[node["uid"]]
        require(target["name"] == node["name"] and target["ip"] == node["ip"]
                and re.fullmatch("[a-zA-Z0-9][a-zA-Z0-9.-]+",target["managementHost"]),
                "management host binding changed")
        command = ["ssh","-F","/dev/null","-oBatchMode=yes","-oIdentitiesOnly=yes",
                   "-oStrictHostKeyChecking=yes","-oGlobalKnownHostsFile=/dev/null",
                   "-oHostKeyAlias="+node["uid"],"-oUserKnownHostsFile="+target["knownHosts"],
                   "-oConnectTimeout=8","-i",target["identityFile"],"root@"+target["managementHost"],
                   "sh","-s","--",*args]
        try:
            return subprocess.run(command,input=script,stdout=subprocess.PIPE,stderr=subprocess.DEVNULL,
                                  timeout=90,check=True).stdout
        except (OSError,subprocess.SubprocessError):
            raise ValueError("management retirement not confirmed") from None
    return run
