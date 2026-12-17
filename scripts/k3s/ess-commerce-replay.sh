#!/usr/bin/env bash
# Replay a trusted, existing benchmark twice without touching the scheduler.
# First create demand, then repeat after joining and HPA stabilization.
set -euo pipefail
umask 077
shop=${1:?benchmark directory}
ns=${2:?namespace}
app=${3:?application}
log=${4:?controller log}
out=${5:?output directory}
mkdir "$out"
ulimit -n 8192
wait_for() {
  local end=$((SECONDS+$1))
  shift
  until "$@"; do
    if (( SECONDS >= end )); then echo "Timeout: $1"; return 1; fi
    sleep 5
  done
}
minimum() {
  [[ $(kubectl -n "$ns" get deploy "$app-rest" -o jsonpath='{.spec.replicas}/{.status.readyReplicas}') == 1/1 ]]
}
snapshot() {
  date +%s
  kubectl -n "$ns" get pods -o wide | grep -F "$app-rest-" || true
  kubectl -n "$ns" top pods | grep -F "$app-rest-" || true
}
bench() {
  local pid
  date +%s.%N >"$out/$1.start"
  (cd "$shop"; PYTHONPATH="$shop/../py/usr/lib/python3/dist-packages" exec python3 -B -u run.py) 2>&1 |
    python3 -I -B -u -c '
import sys, time
with open(sys.argv[1], "x") as stamps:
    for line in sys.stdin:
        print(time.time(), file=stamps, flush=True)
        sys.stdout.write(line)
' "$out/$1.times" >"$out/$1.log" &
  pid=$!
  while kill -0 "$pid" 2>/dev/null; do
    snapshot >>"$out/$1.samples" 2>&1
    sleep 3
  done
  wait "$pid"
  grep -qx CLEAN "$out/$1.log"
  echo "completed $1"
}
[[ "$log" == "-" ]] || wait_for 90 grep -q '"action": "armed"' "$log"
minimum
bench demand
[[ ${6:-} == single ]] && exit 0
wait_for 780 grep -q '"action": "joining-complete"' "$log"
wait_for 420 minimum
bench joined
