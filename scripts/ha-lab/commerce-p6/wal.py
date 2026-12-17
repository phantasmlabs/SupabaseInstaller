"""Reproduce the synchronous writer comparison from local lab measurements."""
import argparse
from pathlib import Path
from collections import Counter
import json
from statistics import median

import report
import writer


def measured(directory, name):
    run = writer.writer_run(directory, name)
    prefix = directory / name
    start, end = [line.split("|") for line in prefix.with_suffix(".wal").read_text().splitlines()]
    if start[4:] != end[4:] or start[4:] != ["on", "on", "on", "FIRST 1 (b)"]:
        raise ValueError("unexpected synchronous commit, fsync, full_page_writes or standby")
    run["wal"] = dict(settings=start[4:], **{key: int(end[i])-int(start[i])
                     for i,key in enumerate(("bytes","sync","writes","full_images"))})
    if run["wal"]["bytes"] <= 0:
        raise ValueError("invalid WAL range")
    starts = [int(line.split()[1]) for line in prefix.with_suffix(".time").read_text().splitlines()]
    for node in "bc":
        samples = []
        for line in prefix.with_suffix("." + node).read_text().splitlines():
            ts, lag, state, pause, age = line.split("|")
            if state != "streaming" or pause != "not paused":
                raise ValueError("unhealthy WAL receiver")
            samples.append((int(ts), int(lag), float(age)))
        for i, stage in enumerate(run["stages"]):
            until = starts[i+1] if i+1 < len(starts) else float("inf")
            selected = [(lag, age) for ts, lag, age in samples if starts[i] <= ts < until]
            stage.setdefault("lag", {})[node] = dict(samples=len(selected),
                over_256k=sum(lag > 262144 for lag,_ in selected),
                peak_bytes=max(lag for lag,_ in selected), max_age=max(age for _,age in selected))
    return run


def summary(data, prefix):
    counts = Counter()
    for name, r in data.items():
        if not name.startswith(prefix):
            continue
        counts.update({k: v for k, v in r["wal"].items() if k != "settings"})
        for stage in r["stages"]:
            counts.update(stage["err"])
            counts["orders"] += stage["ok"][2]
            counts["calls"] += stage["writer"]["calls"]
            counts["sync_samples"] += stage["writer"]["active_samples"].get("SyncRep", 0)
        for m in r["metrics"][-3:]:
            counts["guard_retries"] += m["guard_retries"]
    print(prefix, dict(counts), "WAL bytes/order", round(counts["bytes"]/counts["orders"],2),
          "orders/batch",round(counts["orders"]/counts["calls"],2),
          "SyncRep active samples/1000 orders", round(counts["sync_samples"]*1000/counts["orders"],2))
    writer.diagnostics(data,prefix)


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("source",type=Path)
    parser.add_argument("names",nargs="*")
    parser.add_argument("--save",type=Path)
    args=parser.parse_args()
    data = ({name:measured(args.source,name) for name in args.names}
            if args.names else json.loads(args.source.read_text()))
    for name, run in data.items():
        report.validate(name, run)
    # The isolated SQL experiment used the original proxy. Keep its evidence
    # separate from both the unchanged baseline and the full candidate.
    chosen = {k: v for k, v in data.items() if k != "New4WalA"}
    print("Median")
    report.report(chosen, aggregate=median, precision=4)
    print("Mean")
    report.report(chosen, precision=4)
    for prefix in ("Old","New"):
        summary(chosen,prefix)
    if args.save:
        args.save.write_text(json.dumps(data,indent=2)+"\n")
