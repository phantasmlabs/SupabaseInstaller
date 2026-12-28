"""A member owns a single Pod, container and key set. Only its BEAM child is recoverable."""
import hashlib
import re
import sys
from compute import require

FILES=("ca.crt","node.crt","node.key","cookie","tls.conf")

# Tini forwards termination to the process group and reaps orphaned processes.
# Keep the key directory on the private container filesystem. Nothing survives
# replacement. A child exit parks the member until a new fenced writer admits it.
SUPERVISOR=r"""
set -eu
umask 077
mkdir -m 700 /tmp/rt
while [ ! -f /tmp/rt/go ]; do sleep 1; done
export RELEASE_COOKIE=$(cat /tmp/rt/cookie)
term=initial
publish() {
  echo "$1" > /tmp/rt/status.new
  mv /tmp/rt/status.new /tmp/rt/status
}
while true; do
  publish "running $term"
  result=0
  /app/bin/server || result=$?
  publish "parked $term $result"
  until test -f /tmp/rt/resume; do sleep 1; done
  read -r previous next < /tmp/rt/resume
  test "$previous" = "$term"
  mkdir "/tmp/rt/used-$next"
  rm /tmp/rt/resume
  term=$next
done
"""
BOOT='exec /usr/bin/tini -s -g -- sh -ec \''+SUPERVISOR+"'"

CHECK=r"""
cd /tmp/rt
for f in ca.crt node.crt node.key cookie tls.conf; do
  test -s "$f"
  test ! -L "$f"
done
sha256sum ca.crt node.crt node.key cookie tls.conf > /dev/null
actual=$(sha256sum ca.crt node.crt node.key cookie tls.conf | sha256sum)
test "${actual%% *}" = "$1"
test -f status
test ! -L status
"""

def fingerprint(contents):
    data="".join(hashlib.sha256(contents[f]).hexdigest()+"  "+f+"\n" for f in FILES)
    return hashlib.sha256(data.encode()).hexdigest()


def inspect(call,state,host):
    pin=state["members"][host]
    key=state["fingerprints"][host]
    require(re.fullmatch("[0-9a-f]{64}",key),"unregistered peer credentials")
    raw=call("exec","pod/"+pin["name"],"-c","realtime","--","sh","-ec",CHECK+"cat status",
             "verify",key,timeout=8).decode().strip()
    require(re.fullmatch(r"running (initial|[0-9a-f]{64})|parked (initial|[0-9a-f]{64}) (0|1)",raw),
            "unknown Realtime process exit or state")
    return raw


def resume(call,state,host,term,expected):
    require(re.fullmatch("[0-9a-f]{64}",term) and expected.startswith("parked ")
            and expected.split()[1]!=term,"duplicate Realtime recovery")
    pin=state["members"][host]
    # Link without replacement, only while the same parked child is current.
    script=CHECK+r"""
test "$(cat status)" = "$2"
test ! -e "used-$3"
tmp=$(mktemp ./permit.XXXXXX)
trap 'rm -f "$tmp"' EXIT
printf '%s %s\n' "$4" "$3" > "$tmp"
ln "$tmp" resume
"""
    call("exec","pod/"+pin["name"],"-c","realtime","--","sh","-ec",script,"resume",
         state["fingerprints"][host],expected,term,expected.split()[1],timeout=8)
    print("Realtime authorized child recovery, exit="+expected.split()[2],file=sys.stderr,flush=True)
