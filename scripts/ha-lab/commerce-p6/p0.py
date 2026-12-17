"""Three-arm comparison. All receipts, both writers and every seat must reconcile."""
import argparse
import json
from pathlib import Path
from statistics import mean

import report
import shards


def load(root, tag):
    run = shards.load(root, tag)
    mem = (root / (tag + ".mem")).read_text().splitlines()
    run["available_kib"] = [int(x.split()[1]) for x in mem if x.startswith("MemAvailable:")]
    return run


def verify(tag, run):
    report.validate_client(tag, run)
    shards.validate(tag, run)
    if len(run["available_kib"]) != 7:
        raise ValueError(tag + " missing memory samples")
    for i, writer in enumerate(("a", "d")):
        if writer not in run["writers"]:
            continue
        metrics = run["writers"][writer]["metrics"]
        if any(("resource_budget" in m) != tag.startswith("NewP") for m in metrics):
            raise ValueError(tag + " unexpected P0 configuration")
        if not tag.startswith("NewP"):
            continue
        batches = [m["batch"] for m in metrics[-3:]]
        if any(b["committed"] for seat,b in enumerate(batches) if seat != i):
            raise ValueError(tag + " non-owner commit")
        if sum(b["forwarded"] for b in batches) != batches[i]["received"] or any(
                b["forward_unknown"] for b in batches):
            raise ValueError(tag + " unmatched forwarded purchase")
        if i == 0 and not sum(m["projection_hits"] for m in metrics[-3:]):
            raise ValueError(tag + " no order projections reused")


def row(runs, arm, stage):
    samples = [runs[arm+suffix]["stages"][stage] for suffix in "ABC"]
    failed = sum(x["failed"] for x in samples)
    total = sum(x["success"] for x in samples)+failed
    return [mean(x["rps"] for x in samples),
            mean(x["p95us"] for x in samples)/1000,
            mean(x["p99us"] for x in samples)/1000,
            failed/total*100, mean(x["orders_per_s"] for x in samples)]


def compare(runs):
    for tag, run in runs.items():
        verify(tag, run)
    print("|并发|成功 QPS|P0 相对原双分片|P95 ms|P99 ms|失败率 %|下单/s|")
    print("|---:|---:|---:|---:|---:|---:|---:|")
    for stage in range(1,6):
        values = [row(runs, arm, stage) for arm in ("Old", "New", "NewP")]
        delta = values[2][0]/values[1][0]-1
        items = [" / ".join(format(x, fmt) for x in xs)
                 for xs, fmt in zip(zip(*values), (",.0f",".2f",".2f",".4f",",.0f"))]
        items.insert(1, f"{delta:+.1%}")
        print(f"|{report.STAGES[stage]}|"+"|".join(items)+"|")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("source", type=Path)
    parser.add_argument("--save", type=Path)
    args = parser.parse_args()
    if args.source.is_dir():
        data = {a+b:load(args.source,a+b) for a in ("Old","New","NewP") for b in "ABC"}
    else:
        data = json.loads(args.source.read_text())
    compare(data)
    if args.save:
        args.save.write_text(json.dumps(data,separators=(",",":"))+"\n")
