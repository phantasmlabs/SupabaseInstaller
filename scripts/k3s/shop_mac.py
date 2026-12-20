"""Run the isolated shop adapter and load generator on the client.

Provide an already pinned loopback forward to HTTPS on 28761 and a trusted,
read-only standby psql helper. stdin receives the public anon token on line 1,
then the JSON list of expiring fixture JWTs. Keep stdin open while the remote
safety monitor runs. EOF or any additional input aborts the test.
"""
import argparse
import json
import os
from pathlib import Path
import re
import selectors
import signal
import subprocess
import sys
import time

ROOT = Path(__file__).resolve().parent


def stop(proc):
    if proc is None:
        return
    try:
        if proc.poll() is not None:
            return
        os.killpg(proc.pid, signal.SIGTERM)
        proc.wait(timeout=4)
    except subprocess.TimeoutExpired:
        os.killpg(proc.pid, signal.SIGKILL)
        proc.wait()
    except ProcessLookupError:
        proc.wait()


def run(args, source):
    anon = source.readline(16384).strip()
    raw = source.readline(1024 * 1024)
    tokens = json.loads(raw)
    if (not re.fullmatch(rb'[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+', anon)
            or not isinstance(tokens, list) or len(tokens) != 1000
            or not all(isinstance(t, str) and t for t in tokens)):
        raise ValueError('invalid test credentials')
    env = dict(os.environ, SBI_SHOP_HTTPS=args.domain, SBI_SHOP_ANON=anon.decode(),
               SBI_SHOP_MAC_READER=args.reader)
    client = adapter = None
    try:
        adapter = subprocess.Popen(
            ['node', str(ROOT/'shop_gateway.cjs'), 'local', 'local', args.fixture,
             '127.0.0.1', '38761', 'catalog'], env=env, stdout=subprocess.PIPE,
            start_new_session=True)
        with selectors.DefaultSelector() as monitor:
            monitor.register(source, selectors.EVENT_READ)
            monitor.register(adapter.stdout, selectors.EVENT_READ)
            ready = monitor.select(10)
            if (len(ready) != 1 or ready[0][0].fileobj is not adapter.stdout
                    or adapter.stdout.readline() != b'ready\n'):
                raise RuntimeError('monitor disconnected or adapter unavailable')
            monitor.unregister(adapter.stdout)
            # Read per-second timing reports during the run to avoid pipe backpressure.
            os.set_blocking(adapter.stdout.fileno(), False)
            client = subprocess.Popen(
                [sys.executable, '-B', str(ROOT/'shop_sustain.py'), args.fixture,
                 '--port', '38761', '--concurrency', str(args.concurrency),
                 '--duration', str(args.duration)], stdin=subprocess.PIPE, start_new_session=True)
            client.stdin.write(raw)
            client.stdin.close()
            end = time.monotonic() + args.duration + 45
            while client.poll() is None:
                if monitor.select(.25) or adapter.poll() is not None or time.monotonic() > end:
                    raise RuntimeError('monitor or adapter stopped, or deadline exceeded')
                sys.stderr.buffer.write(adapter.stdout.read() or b'')
            return client.returncode
    finally:
        stop(client)
        stop(adapter)
        if adapter:
            sys.stderr.buffer.write(adapter.stdout.read() or b'')
            adapter.stdout.close()


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('fixture')
    parser.add_argument('--domain', required=True)
    parser.add_argument('--reader', required=True)
    parser.add_argument('--duration', type=int, default=600)
    parser.add_argument('--concurrency', type=int, required=True)
    args = parser.parse_args()
    if not (10 <= args.duration <= 3600 and 1 <= args.concurrency <= 256):
        parser.error('invalid duration or concurrency')
    signal.signal(signal.SIGTERM, lambda *_: sys.exit(143))
    try:
        sys.exit(run(args, sys.stdin.buffer))
    except (ValueError, BrokenPipeError, RuntimeError):
        sys.exit('Shop run aborted. Check credentials, adapter and remote safety monitor.')
