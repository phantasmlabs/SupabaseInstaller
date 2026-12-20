"""Run one continuous shop load through the existing Mac SSH tunnel.

Windows count completions, without reconnecting or pausing between windows.
Include in-flight requests and drain time in the last window and overall QPS.
avg_inflight sums all request durations (including failures) divided by
elapsed time. Window values assign the full duration to the completion
window. The total covers all requests and excludes pacing from durations.
Credentials arrive on stdin, as in shop_client.py. Allow for warmup and drain
when setting the isolated test credentials' lifetime and tunnel timeout.
"""
import argparse
from collections import Counter
from concurrent.futures import ThreadPoolExecutor
import http.client
import json
import math
import random
import re
import statistics
import sys
import threading
import time

from shop_client import request


class Pacer:
    """One aggregate permit clock. A late wake never issues catch-up permits."""
    def __init__(self, rate):
        if not math.isfinite(rate) or rate <= 0:
            raise ValueError("rate must be positive and finite")
        self.period = 1 / rate
        self.next = 0
        self.lock = threading.Lock()

    def acquire(self, stop, deadline):
        # Only the head waiter sleeps. Never hold the results lock here.
        with self.lock:
            while not stop.is_set():
                now = time.monotonic()
                if now >= deadline or self.next >= deadline:
                    return False
                if now >= self.next:
                    self.next = now + self.period
                    return True
                stop.wait(self.next-now)
        return False


class Sample:
    def __init__(self):
        self.latencies = []
        self.busy_ms = 0.0
        self.ops = [0, 0, 0]
        self.failed = [0, 0, 0]
        self.errors = Counter()

    def add(self, op, result, ms):
        self.busy_ms += ms
        if isinstance(result, str):
            self.failed[op] += 1
            self.errors[result] += 1
        else:
            self.latencies.append(ms)
            self.ops[op] += 1

    def merge(self, other):
        self.latencies.extend(other.latencies)
        self.busy_ms += other.busy_ms
        self.errors.update(other.errors)
        for i in range(3):
            self.ops[i] += other.ops[i]
            self.failed[i] += other.failed[i]

    def report(self, kind, start, elapsed, concurrency, rate=None):
        lat = sorted(self.latencies)

        def percentile(fraction):
            return round(lat[int((len(lat)-1)*fraction)], 2) if lat else None
        return dict(kind=kind, start=start, elapsed=elapsed, concurrency=concurrency,
                    rate=rate, avg_inflight=round(self.busy_ms/(1000*elapsed), 4),
                    ops=self.ops, failed_ops=self.failed, errors=self.errors, orders=self.ops[2],
                    qps=round(len(lat)/elapsed, 2), p50=percentile(.5), p95=percentile(.95),
                    p99=percentile(.99))


def emit(row):
    print(json.dumps(row), flush=True)


def record(sample, orders, op, result, ms):
    if op == 2 and not isinstance(result, str):
        if result in orders:
            result = "duplicate"
        else:
            orders.add(result)
    sample.add(op, result, ms)
    if result in ("duplicate", "wrong_order", "wrong_buyer", "wrong_page"):
        return "integrity"
    if sum(sample.failed) >= 8:
        return "errors"


def run(path, port, tokens, concurrency, duration, window=10, rate=None):
    pacer = Pacer(rate) if rate is not None else None

    def connect():
        return http.client.HTTPConnection("127.0.0.1", port, timeout=5)

    conn = connect()
    warm = []
    try:
        for _ in range(6):
            t = time.monotonic()
            if request(conn, path, tokens[0], 0, 0, 1) != 0:
                raise RuntimeError("warmup failed")
            warm.append(1000 * (time.monotonic()-t))
    finally:
        conn.close()
    emit(dict(kind="warmup", warm_ms=statistics.median(warm[1:])))

    lock = threading.Lock()
    stop = threading.Event()
    orders = set()
    total = Sample()
    reason = None
    current = Sample()
    index = slow = 0

    def close_window(end):
        nonlocal current, index, slow, reason
        offset = index * window
        row = current.report("window", timestamp+offset, end-offset, concurrency, rate)
        total.merge(current)
        current = Sample()
        index += 1
        slow = slow+1 if row["p95"] is None or row["p95"] >= 1000 else 0
        if slow >= 3 and not reason:
            reason = "sustained_latency"
            stop.set()
        emit(row)

    def advance(now, completing=False):
        # Serialize completion accounting with rollover, even if the main
        # thread wakes late. No request can be counted in two windows.
        while (index+1)*window < duration and (index+1)*window <= now:
            if completing and now == (index+1)*window:
                break
            close_window((index+1)*window)

    def worker(number):
        nonlocal reason
        rng = random.Random(72431 + number)
        conn = connect()
        try:
            while not stop.is_set() and time.monotonic() < start+duration:
                roll = rng.randrange(10)
                op = 0 if roll < 5 else 1 if roll < 8 else 2
                sku, user = rng.randint(1, 50000), rng.randrange(1000)
                if pacer and not pacer.acquire(stop, start+duration):
                    break
                t = time.monotonic()
                try:
                    result = request(conn, path, tokens[user], user, op, sku)
                except (OSError, http.client.HTTPException, ValueError, KeyError, TypeError, IndexError) as exc:
                    conn.close()  # never retry an uncertain write
                    result = type(exc).__name__
                ms = 1000 * (time.monotonic()-t)
                with lock:
                    advance(time.monotonic()-start, completing=True)
                    failure = record(current, orders, op, result, ms)
                    if failure:
                        reason = reason or failure
                        stop.set()
        finally:
            conn.close()

    timestamp, start = time.time(), time.monotonic()
    with ThreadPoolExecutor(concurrency) as pool:
        futures = [pool.submit(worker, i) for i in range(concurrency)]
        while not stop.is_set():
            with lock:
                now = time.monotonic()-start
                advance(now)
                remaining = min(duration, (index+1)*window)-now
            if remaining <= 0:
                break
            stop.wait(remaining)
        for future in futures:
            future.result()

    elapsed = time.monotonic()-start
    advance(elapsed)
    if elapsed > index*window:
        close_window(elapsed)
    row = total.report("total", timestamp, elapsed, concurrency, rate)
    row.update(stop_reason=reason, windows=index)
    emit(row)
    return not reason and not total.errors and row["p95"] is not None and row["p95"] < 500


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("fixture")
    parser.add_argument("--port", type=int, default=28761)
    parser.add_argument("--concurrency", type=int, required=True)
    parser.add_argument("--duration", type=int, default=600)
    parser.add_argument("--rate", type=float, help="aggregate requests per second cap across all clients")
    args = parser.parse_args()
    if args.rate is not None and not (math.isfinite(args.rate) and args.rate > 0):
        parser.error("rate must be positive and finite")
    if not (re.fullmatch("sbi_shop_[a-z0-9]+", args.fixture) and 1 <= args.port <= 65535
            and 1 <= args.concurrency <= 256 and 10 <= args.duration <= 3600):
        parser.error("invalid fixture, port, concurrency or duration")
    try:
        tokens = json.loads(sys.stdin.buffer.readline(1024*1024))
    except ValueError:
        parser.error("missing or invalid test credentials")
    if not isinstance(tokens, list) or len(tokens) != 1000 or not all(isinstance(t, str) and t for t in tokens):
        parser.error("invalid test credentials")
    sys.exit(0 if run("/rpc/"+args.fixture, args.port, tokens, args.concurrency, args.duration, rate=args.rate) else 1)
