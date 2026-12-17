"""Validate P4 balanced-client output and report repeated P6 comparisons."""
import argparse
import json
from pathlib import Path
from statistics import mean

STAGES = [12, 96, 192, 384, 768, 1536, 12]


def load(directory, name):
    def lines(suffix):
        return (directory / (name + suffix)).read_text().splitlines()
    return dict(stages=list(map(json.loads, lines(".jsonl"))), metrics=list(map(json.loads, lines(".m"))),
                audit=lines(".audit"))


def validate_client(name, run):
    stages = run["stages"]
    if [r["n"] for r in stages] != STAGES:
        raise ValueError(name + " incomplete run")
    for row in stages:
        if (not row["split"] or sum(row["ok"]) != row["success"] or
                sum(row["err"].values()) != row["failed"] or row["seat"] != name):
            raise ValueError(name + " invalid client counts")


def validate(name, run):
    validate_client(name, run)
    if len(run["metrics"]) != len(STAGES)*3:
        raise ValueError(name + " missing metrics")
    stages = run["stages"]
    buys = sum(x["ok"][2] for x in stages)
    if run["audit"][:2] != [str(buys) + "|0"]*2:
        raise ValueError(name + " receipt, amount or inventory mismatch")
    if {tuple(line.split("|")[:3]) for line in run["audit"][2:]} != {
            ("b", "streaming", "sync"), ("c", "streaming", "async")}:
        raise ValueError(name + " invalid replication topology")
    # Both arms of a writer-only comparison use the P6 proxy.
    p6 = run.get("proxy") == "p6" or name.startswith("New")
    for m in run["metrics"]:
        if not m["ready"] or ("peer_merged" in m) != p6:
            raise ValueError(name + " unexpected cache configuration")


def report(runs, aggregate=mean, precision=3, extra_validation=None):
    for name, run in runs.items():
        if extra_validation is None:
            validate(name, run)
            continue
        validate_client(name, run)
        extra_validation(name, run)
    def stats(prefix, index):
        rows = [v["stages"][index] for k,v in runs.items() if k.startswith(prefix)]
        if len(rows) < 2:
            raise ValueError("two repetitions per configuration required")
        failed = sum(r["failed"] for r in rows)
        return (aggregate(r["rps"] for r in rows), aggregate(r["p95us"] for r in rows)/1000,
                aggregate(r["p99us"] for r in rows)/1000, 100*failed/(failed+sum(r["success"] for r in rows)),
                aggregate(r["orders_per_s"] for r in rows))
    print("|并发|成功 QPS 前 → 后|变化|P95 ms 前 → 后|P99 ms 前 → 后|失败率前 → 后|下单/s 前 → 后|")
    print("|---:|---:|---:|---:|---:|---:|---:|")
    for i, n in enumerate(STAGES[1:-1], 1):
        a, b = stats("Old", i), stats("New", i)
        print(f"|{n}|{a[0]:,.0f} → {b[0]:,.0f}|{b[0]/a[0]-1:+.1%}|{a[1]:.2f} → {b[1]:.2f}|"
              f"{a[2]:.2f} → {b[2]:.2f}|{a[3]:.{precision}f}% → {b[3]:.{precision}f}%|{a[4]:,.0f} → {b[4]:,.0f}|")


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("source", type=Path)
    parser.add_argument("runs", nargs="*")
    parser.add_argument("--save", type=Path)
    parser.add_argument("--candidate", nargs="+", help="select the measured P6 variant, e.g. New4V2E New4V2F")
    args = parser.parse_args()
    data = ({name: load(args.source, name) for name in args.runs}
            if args.runs else json.loads(args.source.read_text()))
    for name, run in data.items():
        if extra_validation is None:
            validate(name, run)
            continue
        validate_client(name, run)
        extra_validation(name, run)
    if args.candidate and not all(k.startswith("New") and k in data for k in args.candidate):
        parser.error("missing P6 candidate")
    selected = {k: v for k, v in data.items()
                if k.startswith("Old") or not args.candidate or k in args.candidate}
    report(selected)
    if args.save:
        args.save.write_text(json.dumps(data, indent=2) + "\n")
