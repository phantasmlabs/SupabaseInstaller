"""Small, bounded logical write streams across a simulated seat failure."""
from concurrent.futures import ThreadPoolExecutor
from contextlib import contextmanager
import hashlib
import math
import random
import threading
import time

from fixture import NODES, WRITERS
from scenarios import require, wait


CLIENTS = 6
TABLE = "public.ha_seat_receipts"


def _statement(lane, seq):
    # A lost reply can mean the insert committed. A retry may confirm only
    # that exact key and payload. An unrelated conflict must never count.
    return f"""WITH saved AS (
      INSERT INTO {TABLE} VALUES ({lane},{seq},'lane-{lane}-{seq}')
      ON CONFLICT (lane,seq) DO NOTHING RETURNING 1)
    SELECT 'created' FROM saved
    UNION ALL SELECT 'recovered' FROM {TABLE}
    WHERE lane={lane} AND seq={seq} AND payload='lane-{lane}-{seq}';"""


class RetryGate:
    """One retry in flight for the cohort. First attempts never take this lock."""

    def __init__(self):
        self.lock = threading.Lock()
        self.failures = 0
        self.next_probe = 0

    def retry(self, send, cancel, deadline):
        while not cancel.is_set():
            require(time.monotonic() < deadline, "retry queue timed out")
            if not self.lock.acquire(timeout=0.1):
                continue
            try:
                now = time.monotonic()
                if self.next_probe == 0:
                    self.next_probe = now + 0.35
                cancel.wait(max(0, min(deadline, self.next_probe) - now))
                if cancel.is_set():
                    return None
                require(time.monotonic() < deadline, "retry deadline reached")
                result = send()
                if result is None:
                    self.failures = min(self.failures + 1, 3)
                    base = min(0.35 * 2**self.failures, 1.5)
                    self.next_probe = time.monotonic() + random.uniform(0.75 * base, base)
                else:
                    # Queue the outstanding retries behind a successful probe.
                    # New logical operations still follow the normal cadence.
                    self.failures = 0
                    self.next_probe = time.monotonic()
                return result
            finally:
                self.lock.release()
        return None


def _stream(lab, lane, ready, finish, cancel, gate=None, trace=None):
    deadline = time.monotonic() + 155
    times, delays = [], []
    retries = replays = after = 0
    while not cancel.is_set():
        seq = len(times) + 1
        query = _statement(lane, seq)
        previous_retries = retries
        start = time.monotonic()
        def send():
            sent = time.monotonic()
            result = lab.query("writer", query, optional=True)
            if trace is not None:
                trace.append((sent, time.monotonic(), retries > previous_retries, result))
            return result

        # Each worker has exactly one outstanding logical transaction.
        while not cancel.is_set():
            require(time.monotonic() < deadline, "seat write stream did not recover")
            if gate is not None and retries > previous_retries:
                result = gate.retry(send, cancel, deadline)
            else:
                result = send()
            if result is None:
                retries += 1
                if gate is None:
                    cancel.wait(0.35)
                continue
            require(result == "created" or (result == "recovered" and retries > previous_retries),
                    "unconfirmed or divergent logical write")
            replays += result == "recovered"
            break
        if cancel.is_set():
            return None
        done = time.monotonic()
        times.append(done)
        delays.append(done - start)
        if seq == 3:
            ready.set()
        if finish.is_set():
            after += 1
            if after == 4:
                return times, delays, retries, replays
        cancel.wait(0.15)
    return None


def _check(counts):
    expected = ",".join(f"{i}:{j}:lane-{i}-{j}" for i, n in enumerate(counts) for j in range(1, n + 1))
    digest = hashlib.sha256(expected.encode()).hexdigest()
    return (f"SELECT count(*)={sum(counts)} AND encode(sha256(convert_to(string_agg("
            f"lane::text||':'||seq::text||':'||payload,',' ORDER BY lane,seq),'UTF8')),'hex')='{digest}' FROM {TABLE};")


def reconcile(lab, nodes=NODES, routes=WRITERS):
    check = _check(lab.report["seatLoad"]["confirmedByClient"])
    wait("all client receipts on each database", lambda: all(lab.sql(n, check, True) == "t" for n in nodes), limit=25)
    require(all(lab.query(r, check) == "t" for r in routes), "logical write receipts differ across routes")


def _metrics(results):
    counts = [len(r[0]) for r in results]
    delays = sorted(t for r in results for t in r[1])
    gaps = [b - a for times, *_ in results for a, b in zip(times, times[1:])]
    return dict(clients=len(results), confirmedRows=sum(counts), confirmedByClient=counts,
                retries=sum(r[2] for r in results), recoveredReceipts=sum(r[3] for r in results),
                maxClientGapMs=round(max(gaps)*1000), maxLogicalLatencyMs=round(delays[-1]*1000),
                p95Ms=round(delays[math.ceil(len(delays)*0.95)-1]*1000),
                p99Ms=round(delays[math.ceil(len(delays)*0.99)-1]*1000))


def _cohort(results, traces, window):
    metrics = _metrics(results)
    starts, waits = [], []
    first = []
    elapsed = 0
    for lane in traces:
        recovered = next((end for sent, end, _, outcome in lane
                          if sent >= window["fenced"] and outcome == "created"), None)
        require(recovered is not None, "missing post-fence write confirmation")
        first.append(round((recovered - window["start"]) * 1000))
        for i, (sent, end, retry, _) in enumerate(lane):
            elapsed += end - sent
            if retry:
                starts.append(sent)
                waits.append(sent - lane[i-1][1])
    starts.sort()
    left = peak = 0
    for right, moment in enumerate(starts):
        while starts[left] <= moment - 1:
            left += 1
        peak = max(peak, right - left + 1)
    attempts = sum(map(len, traces))
    require(len(starts) == metrics["retries"] and attempts == metrics["confirmedRows"] + len(starts),
            "write attempt counts diverged")
    metrics.update(attempts=attempts, attemptsPerRow=round(attempts / metrics["confirmedRows"], 3),
                   peakRetriesPerSecond=peak, firstNewWriteMs=min(first), allClientsWritingMs=max(first),
                   firstNewWriteByClientMs=first, totalQueryMs=round(elapsed*1000),
                   totalRetryWaitMs=round(sum(waits)*1000))
    return metrics


@contextmanager
def writing(lab, primary, compare_retries=False):
    lab.sql(primary, f"""CREATE TABLE {TABLE}(lane int, seq int, payload text NOT NULL, PRIMARY KEY (lane,seq));
        GRANT INSERT,SELECT ON {TABLE} TO ha_probe;""")
    count = CLIENTS * (2 if compare_retries else 1)
    ready = [threading.Event() for _ in range(count)]
    window = {}
    traces = [[] for _ in range(count)]
    gate = RetryGate()
    cancel, finish = threading.Event(), threading.Event()
    with ThreadPoolExecutor(max_workers=count) as pool:
        jobs = [pool.submit(_stream, lab, i, ready[i], finish, cancel,
                            gate if compare_retries and i % 2 else None, traces[i]) for i in range(count)]
        try:
            wait("all clients writing before seat loss", lambda: all(e.is_set() for e in ready), limit=12, interval=0.1)
            yield window
            finish.set()
            results = [job.result(timeout=25) for job in jobs]
        finally:
            cancel.set()

    lab.report["seatLoad"] = _metrics(results)
    if compare_retries:
        lab.report["retryComparison"] = dict(
            fencedMs=round((window["fenced"] - window["start"])*1000),
            fixed=_cohort(results[::2], traces[::2], window),
            coordinated=_cohort(results[1::2], traces[1::2], window))
    reconcile(lab, NODES[1:], (WRITERS[1], "writer"))
    lab.log("all concurrent clients resumed through the surviving writer",
            confirmedRows=lab.report["seatLoad"]["confirmedRows"])
