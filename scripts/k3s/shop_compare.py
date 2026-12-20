"""Compare matched shop_client ramps without dropping slow or incomplete rounds."""
import argparse
import json
import statistics
from pathlib import Path


def ramp(path, arm=None):
    rows = []
    active = arm is None
    verified = False
    for line in Path(path).read_text().splitlines():
        if arm is not None and line in ("before", "after"):
            active = line == arm
        if not active:
            continue
        if arm is not None and "|" in line and not line.startswith("{"):
            counts, mismatch = line.split()
            if not rows or mismatch != "0" or counts.split("|") != [str(rows[-1]["orders"])] * 3:
                raise ValueError(f"{path}: ledger mismatch")
            verified = True
        if not line.startswith("{"):
            continue
        row = json.loads(line)
        if "concurrency" in row:
            rows.append(row)
    if arm is not None and not verified:
        raise ValueError(f"{path}: missing ledger")
    if [r["concurrency"] for r in rows] != [8, 16, 32, 64]:
        raise ValueError(f"{path}: incomplete or unmatched ramp")
    for row in rows:
        if sum(row["failed_ops"]) != sum(row["errors"].values()):
            raise ValueError(f"{path}: inconsistent failure counts")
        if not 10 <= row["elapsed"] <= 16 or row["p95"] is None:
            raise ValueError(f"{path}: invalid window")
    return rows


def summarize(rows):
    rates = [row["qps"] for row in rows]
    latency = [row["p95"] for row in rows]
    failures = sum(sum(row["failed_ops"]) for row in rows)
    requests = failures + sum(sum(row["ops"]) for row in rows)
    return dict(rounds=len(rows), qps=round(statistics.mean(rates), 2),
                min_qps=min(rates), max_qps=max(rates),
                qps_cv_pct=round(statistics.pstdev(rates)*100/statistics.mean(rates), 2),
                mean_p95_ms=round(statistics.mean(latency), 2),
                p95_over_target=sum(p >= 500 for p in latency),
                failures=failures, requests=requests, failure_pct=round(failures*100/requests, 4))


def compare(before=None, after=None, docker=None):
    if docker:
        if before or after:
            raise ValueError("choose docker logs or separate client logs")
        before = after = docker
    if not before or not after:
        raise ValueError("missing comparison runs")
    if len(before) != len(after) or len(before) < 2:
        raise ValueError("need the same number of rounds per arm, at least two")
    runs = [[ramp(path, arm if docker else None) for path in files]
            for arm, files in (("before", before), ("after", after))]
    return [{"concurrency": n, "before": summarize([r[i] for r in runs[0]]),
             "after": summarize([r[i] for r in runs[1]])}
            for i, n in enumerate((8, 16, 32, 64))]


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--before", nargs="+")
    parser.add_argument("--after", nargs="+")
    parser.add_argument("--docker", nargs="+", help="paired shop_router_bench logs, including ledger checks")
    print(json.dumps(compare(**vars(parser.parse_args())), indent=2))
