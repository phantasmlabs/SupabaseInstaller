#!/usr/bin/env python3
"""Summarize one or more psql -qAt EXPLAIN (FORMAT JSON) results from stdin.

No connection or SQL execution. Only return counters and fixed labels, never
plan expressions, object names, literal values or SQL text.
"""

import json
import math
import sys


def number(data, key):
    value = data.get(key)
    if value is None:
        return None
    if type(value) not in (int, float) or value < 0 or not math.isfinite(value):
        raise ValueError
    return value


def summarize(doc):
    if not isinstance(doc, dict) or not isinstance(doc.get("Plan"), dict):
        raise ValueError
    root = doc["Plan"]
    report = {
        "execution_ms": number(doc, "Execution Time"),
        "planning_ms": number(doc, "Planning Time"),
        "rows": number(root, "Actual Rows"),
        # Buffer counters already include child nodes.
        "shared_hits": number(root, "Shared Hit Blocks"),
        "shared_reads": number(root, "Shared Read Blocks"),
        "temp_writes": number(root, "Temp Written Blocks"),
        "seq_scans": 0,
        "index_scans": 0,
        "bitmap_heap_scans": 0,
        "sort_nodes": 0,
        "spill_nodes": 0,
        "estimate_mismatches": 0,
    }
    stack = [(root, False)]
    while stack:
        node, limited = stack.pop()
        if not isinstance(node, dict) or not isinstance(node.get("Node Type"), str):
            raise ValueError
        kind = node["Node Type"]
        report["seq_scans"] += kind == "Seq Scan"
        report["index_scans"] += kind in ("Index Scan", "Index Only Scan", "Bitmap Index Scan")
        report["bitmap_heap_scans"] += kind == "Bitmap Heap Scan"
        report["sort_nodes"] += kind in ("Sort", "Incremental Sort")
        report["spill_nodes"] += (node.get("Sort Space Type") == "Disk"
                                  or (number(node, "Hash Batches") or 0) > 1)
        # A parent Limit may stop its child before the estimated rows can be
        # fetched. Do not flag that as a cardinality error.
        actual, planned = number(node, "Actual Rows"), number(node, "Plan Rows")
        if actual is not None and planned is not None and number(node, "Actual Loops"):
            if not (limited and actual < planned):
                report["estimate_mismatches"] += max(actual, planned) >= 10 * max(1, min(actual, planned))
        children = node.get("Plans", [])
        if not isinstance(children, list):
            raise ValueError
        stack.extend((child, limited or kind == "Limit") for child in children)
    return report


def reports(text):
    decoder = json.JSONDecoder()
    offset = 0
    results = []
    while offset < len(text):
        if text[offset].isspace():
            offset += 1
            continue
        batch, offset = decoder.raw_decode(text, offset)
        if not isinstance(batch, list) or not batch:
            raise ValueError
        results.extend(summarize(doc) for doc in batch)
    if not results:
        raise ValueError
    return results


if __name__ == "__main__":
    try:
        print(json.dumps(reports(sys.stdin.read()), indent=2))
    except (ValueError, OverflowError, RecursionError):
        sys.exit("Expected PostgreSQL JSON plans with numeric counters")
