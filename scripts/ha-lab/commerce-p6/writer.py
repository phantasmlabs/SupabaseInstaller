"""Combine stage-specific proxy counters with active writer wait samples."""
import argparse
import json
from collections import Counter
from pathlib import Path

import report


def writer_run(directory, name):
    run = report.load(directory, name)
    run["proxy"] = "p6"
    report.validate(name, run)
    prefix = directory / name
    starts = [list(map(int, row.split())) for row in prefix.with_suffix(".time").read_text().splitlines()]
    if [s[0] for s in starts] != report.STAGES:
        raise ValueError("stage markers do not match")
    samples = []
    for line in prefix.with_suffix(".wait").read_text().splitlines():
        if not line.strip():
            continue
        ts, event, count = line.split("|")
        samples.append((int(ts), event, int(count)))
    last = Counter()
    for i, stage in enumerate(run["stages"]):
        end = starts[i+1][1] if i+1 < len(starts) else float("inf")
        waits = Counter()
        for sec, event, count in samples:
            if starts[i][1] <= sec < end:
                waits[event] += count
        current = Counter()
        for m in run["metrics"][3*i:3*i+3]:
            current.update(m["batch"])
        delta = current - last
        last = current
        if not waits or not delta["rows"] or not delta["calls"]:
            raise ValueError("missing samples or counters")
        stage["writer"] = dict(active_samples=waits, rows=delta["rows"], calls=delta["calls"],
                               queue_us=delta["queue_us"], sql_us=delta["sql_us"])
    run["statements"] = []
    for line in prefix.with_suffix(".stat").read_text().splitlines():
        calls, total, avg, wal, sql = line.split("|")
        run["statements"].append(dict(calls=int(calls), total_ms=int(total), mean_ms=float(avg),
                                      wal_bytes=int(wal), prefix=sql.strip()))
    return run


def diagnostics(data, prefix):
    runs = [run for key, run in data.items() if key.startswith(prefix)]
    for i in (3, 4, 5):
        counts, waits = Counter(), Counter()
        for run in runs:
            stage = run["stages"][i]
            waits.update(stage["writer"]["active_samples"])
            counts.update({k: v for k, v in stage["writer"].items() if k != "active_samples"})
        print(prefix, report.STAGES[i], "queue ms/order, SQL ms/batch, lock %, sync %",
              round(counts["queue_us"]/counts["rows"]/1000, 2),
              round(counts["sql_us"]/counts["calls"]/1000, 2),
              round(waits["transactionid"]*100/sum(waits.values()), 2),
              round(waits["SyncRep"]*100/sum(waits.values()), 2))


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("source", type=Path)
    parser.add_argument("names", nargs="*")
    parser.add_argument("--save", type=Path)
    args = parser.parse_args()
    data = ({name: writer_run(args.source, name) for name in args.names}
            if args.names else json.loads(args.source.read_text()))
    report.report(data)
    for prefix in ("Old", "New"):
        diagnostics(data, prefix)
    if args.save:
        args.save.write_text(json.dumps(data, indent=2) + "\n")
