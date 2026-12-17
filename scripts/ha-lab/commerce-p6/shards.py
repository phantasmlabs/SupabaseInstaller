"""Audit every writer independently before aggregating client timings."""
import json
import sys
from pathlib import Path
import report


def load(root, tag):
    def lines(ext):
        return (root / (tag + ext)).read_text().splitlines()

    return dict(stages=list(map(json.loads, lines(".jsonl"))), writers={
        name: dict(metrics=list(map(json.loads, lines(suffix))), audit=lines("." + name + ".audit"))
        for name, suffix in ([("a", ".m"), ("d", ".m2")] if tag.startswith("New") else [("a", ".m")])
    })


def validate(tag, run):
    writers = run["writers"]
    if set(writers) != ({"a","d"} if tag.startswith("New") else {"a"}):
        raise ValueError("unexpected writers")
    total = 0
    for name, writer in writers.items():
        audit, metrics = writer["audit"], writer["metrics"]
        expected = ("b","c") if name == "a" else ("e","f")
        actual = sorted(tuple(x.split("|")[:3]) for x in audit[2:])
        if actual != [(expected[0],"streaming","sync"),(expected[1],"streaming","async")]:
            raise ValueError(tag + " invalid replication topology")
        count = int(audit[0].split("|")[0])
        if not count or audit[:2] != [f"{count}|0"]*2 or len(metrics) != 21:
            raise ValueError(tag + " bad inventory")
        if any(not m["ready"] or "peer_merged" not in m for m in metrics):
            raise ValueError(tag + " invalid cache")
        if sum(m["batch"]["committed"] for m in metrics[-3:]) != count:
            raise ValueError(tag + " commit mismatch")
        total += count
    if total != sum(r["ok"][2] for r in run["stages"]):
        raise ValueError(tag + " orders do not match receipts")


if __name__ == "__main__":
    src = Path(sys.argv[1])
    if src.is_dir():
        runs = {tag:load(src, tag) for tag in sys.argv[3:]}
    else:
        runs = json.loads(src.read_text())
    report.report(runs, precision=4, extra_validation=validate)
    if src.is_dir():
        Path(sys.argv[2]).write_text(json.dumps(runs, separators=(",",":"))+"\n")
