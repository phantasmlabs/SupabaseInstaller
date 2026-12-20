"""Sample Linux process CPU as JSONL. No command lines or raw task names.

cpu_pct units are percent of one logical CPU (100 = one core). busy_pct
is host-wide, excluding iowait and steal. Only tasks present in consecutive
snapshots contribute CPU, so short-lived tasks may be underrepresented.
"""
import argparse
import json
import os
import time
from pathlib import Path

GROUPS = ("nginx", "node", "postgrest", "postgres", "k3s", "sshd",
          "gateway", "fixture", "other")
NAMES = {key.encode(): key for key in GROUPS[:6]}
NAMES.update({b".postgres-wrapp": "postgres", b"kubectl": "k3s", b"k3s-server": "k3s", b"k3s-agent": "k3s", b"sshd-session": "sshd",
              b"sshd-auth": "sshd", b"nodejs": "node"})


def process(raw):
    # comm may contain spaces, ')' and newlines. Fields after it start at 3.
    head, fields = raw.rsplit(b") ", 1)
    name = head.split(b"(", 1)[1]
    rest = fields.split()
    return int(rest[19]), NAMES.get(name, "other"), int(rest[11]) + int(rest[12])


def snapshot(root="/proc"):
    tasks = {}
    skipped = 0
    with os.scandir(root) as entries:
        for item in entries:
            if not item.name.isdigit():
                continue
            try:
                with open(item.path + "/stat", "rb") as stat:
                    start, group, ticks = process(stat.read())
                tasks[(int(item.name), start)] = group, ticks
            except (OSError, ValueError, IndexError):
                skipped += 1  # exit or a restricted task
    with open(root + "/stat", "rb") as stat:
        host = tuple(map(int, stat.readline().split()[1:9]))
    if len(host) != 8:
        raise ValueError("missing aggregate CPU counters")
    return time.monotonic(), tasks, host, skipped


def delta(before, after, hz, labels):
    t0, prev, old, _ = before
    t1, curr, new, skipped = after
    elapsed = t1 - t0
    groups = dict.fromkeys(GROUPS, 0)
    for key, (group, ticks) in curr.items():
        if key in prev:
            groups[labels.get(key, group)] += max(0, ticks - prev[key][1])
    diff = [max(0, b-a) for a, b in zip(old, new)]
    total = sum(diff)
    busy = sum(diff[:3]) + sum(diff[5:7])
    return dict(time=round(time.time(), 3), seconds=round(elapsed, 4),
                busy_pct=round(100 * busy / total, 2) if total else None,
                steal_pct=round(100 * diff[7] / total, 2) if total else None,
                cpu_pct={k: round(100 * v / (hz * elapsed), 2) for k, v in groups.items()},
                skipped=skipped)


def service_cpu():
    # Include exited child processes (notably short-lived kubectl calls).
    result = {}
    for unit in ("sbi-project-ess", "sbi-project-servers", "sbi-manager",
                 "sbi-rest-gateway", "sbi-view", "k3s", "nginx"):
        try:
            fields = Path("/sys/fs/cgroup/system.slice", unit + ".service", "cpu.stat").read_text()
            result[unit] = int(dict(line.split() for line in fields.splitlines())["usage_usec"])
        except (OSError, ValueError, KeyError):
            continue
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--duration", type=int, default=120, help="seconds (1..3600)")
    parser.add_argument("--gateway-pid", type=int)
    parser.add_argument("--fixture-pid", type=int)
    args = parser.parse_args()
    if not 1 <= args.duration <= 3600:
        parser.error("invalid duration")
    hz = os.sysconf("SC_CLK_TCK")
    prev = snapshot()
    labels = {}
    for group, pid in (("gateway", args.gateway_pid), ("fixture", args.fixture_pid)):
        if pid is None:
            continue
        key = next((k for k in prev[1] if k[0] == pid), None)
        if not key or key in labels:
            parser.error("missing or duplicate process")
        labels[key] = group
    previous = service_cpu()
    start = prev[0]
    for second in range(1, args.duration + 1):
        target = start + second
        if time.monotonic() >= target:
            continue
        time.sleep(max(0, target - time.monotonic()))
        curr = snapshot()
        services = service_cpu()
        row = delta(prev, curr, hz, labels)
        row["service_pct"] = {k: round((v - previous[k]) / (10000 * (curr[0]-prev[0])), 2)
                              for k,v in services.items() if k in previous and v >= previous[k]}
        previous = services
        print(json.dumps(row, separators=(",", ":")), flush=True)
        prev = curr


if __name__ == "__main__":
    main()
