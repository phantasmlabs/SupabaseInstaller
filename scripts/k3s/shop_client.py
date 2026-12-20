"""Run the shop workload on a separate client via a loopback SSH forward.

Read one JSON array of 1,000 short-lived test JWTs from a trusted pipe.
Never print tokens, request headers or response bodies.
"""
import argparse
import concurrent.futures
import http.client
import json
import random
import re
import statistics
import sys
import time
from collections import Counter

STAGES = [(8, 10), (16, 10), (32, 10), (64, 10), (16, 15), (32, 15)]


def request(conn, path, token, user, op, sku):
    conn.request("POST", path, json.dumps(dict(op=op, sku=sku)),
                 {"Content-Type": "application/json", "Authorization": "Bearer " + token})
    response = conn.getresponse()
    body = response.read()
    if response.status != 200:
        # Only include well-formed PostgREST error identifiers. Never print
        # upstream messages or details, which can include user input.
        try:
            code = json.loads(body).get("code")
        except (ValueError, AttributeError):
            code = None
        if isinstance(code, str) and re.fullmatch(r"PGRST[0-9]{3}", code):
            return f"{response.status}/{code}"
        return str(response.status)
    data = json.loads(body)
    if op == 0:
        expected = (sku // 100 % 20) * 2000 + (sku % 100 or 100)
        if [row["id"] for row in data] != list(range(expected, expected + 2000, 100)):
            return "wrong_page"
    elif op == 1:
        if len(data) != 10 or any(row["buyer"] != user for row in data):
            return "wrong_buyer"
    elif type(data) is not int or data <= 100000:
        return "wrong_order"
    else:
        return data
    return 0


def run(path, port, tokens, stages=STAGES, *, connection=None, on_order=None):
    orders = set()
    def connect():
        if connection is not None:
            return connection()
        return http.client.HTTPConnection("127.0.0.1", port, timeout=5)

    warm = []
    conn = connect()
    try:
        for _ in range(6):
            start = time.monotonic()
            if request(conn, path, tokens[0], 0, 0, 1) != 0:
                raise RuntimeError("Warmup failed")
            warm.append(1000 * (time.monotonic() - start))
    finally:
        conn.close()
    print(json.dumps(dict(warm_ms=statistics.median(warm[1:]))), flush=True)

    for index, stage in enumerate(stages):
        n, duration = stage[:2]
        rate = stage[2] if len(stage) == 3 else None
        if rate is not None and rate <= 0:
            raise ValueError("expected a positive offered request rate")
        def worker(number):
            rng = random.Random(72431 + 1000 * index + number)
            conn = connect()
            due = start + number/rate if rate else None
            try:
                while time.monotonic() < end and len(errors) < 8:
                    if rate:
                        delay = due - time.monotonic()
                        if delay > 0:
                            time.sleep(delay)
                        now = time.monotonic()
                        if now >= end or len(errors) >= 8:
                            break
                        # Stagger workers. Never accumulate unbounded catch-up
                        # bursts if this client or the database stalls.
                        due = max(due+n/rate, now)
                    roll = rng.randrange(10)
                    op = 0 if roll < 5 else 1 if roll < 8 else 2
                    sku, user = rng.randint(1, 50000), rng.randrange(1000)
                    t = time.monotonic()
                    try:
                        result = request(conn, path, tokens[user], user, op, sku)
                    except (OSError, http.client.HTTPException, ValueError, KeyError, TypeError) as err:
                        conn.close()
                        result = type(err).__name__
                    finished = time.monotonic()
                    samples.append((op, result, user, sku, 1000 * (finished - t), int(finished-start)))
                    if isinstance(result, str):
                        errors.append(result)
            finally:
                conn.close()

        samples, errors, lat, ops = [], [], [], [0, 0, 0]
        failed_ops = [0, 0, 0]
        timestamp = time.time()
        start = time.monotonic()
        end = start + duration
        with concurrent.futures.ThreadPoolExecutor(n) as pool:
            list(pool.map(worker, range(n)))
        elapsed = time.monotonic() - start
        seconds = Counter()
        for op, result, user, sku, ms, second in samples:
            if isinstance(result, str):
                failed_ops[op] += 1
                continue
            if result and result in orders:
                errors.append("duplicate")
                failed_ops[op] += 1
                continue
            if result:
                orders.add(result)
                if on_order is not None:
                    on_order(result, user, sku)
            lat.append(ms)
            ops[op] += 1
            seconds[second] += 1
        lat.sort()
        def percentile(p):
            return round(lat[int((len(lat)-1)*p)], 2) if lat else None
        windows = {}
        if rate:
            windows["target_qps"] = rate
        if on_order is not None:
            complete = int(min(duration, elapsed))
            windows["peak_1s"] = max((seconds[i] for i in range(complete)), default=None)
            windows["minute_qps"] = [round(sum(seconds[i] for i in range(t-60, t))/60, 2)
                                     for t in range(60, complete+1, 60)]
        print(json.dumps(dict(start=timestamp, concurrency=n, elapsed=elapsed, ops=ops, **windows,
                              qps=round(len(lat)/elapsed, 2), p50=percentile(.5),
                              p95=percentile(.95), p99=percentile(.99),
                              errors=Counter(errors), failed_ops=failed_ops,
                              orders=len(orders))), flush=True)
        if errors or not lat or percentile(.95) >= 500:
            return False
        if index < len(stages)-1:
            time.sleep(4)
    return True


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("fixture")
    parser.add_argument("--port", type=int, default=28761)
    parser.add_argument("--ramp-only", action="store_true", help="skip optional 16/32 repeats")
    args = parser.parse_args()
    if not re.fullmatch("sbi_shop_[a-z0-9]+", args.fixture):
        parser.error("invalid fixture")
    line = sys.stdin.buffer.readline(1024 * 1024)
    if not line:
        parser.error("missing test credentials")
    tokens = json.loads(line)
    if len(tokens) != 1000 or not all(isinstance(t, str) for t in tokens):
        parser.error("invalid test credentials")
    sys.exit(0 if run("/rpc/" + args.fixture, args.port, tokens, STAGES[:4] if args.ramp_only else STAGES) else 1)
