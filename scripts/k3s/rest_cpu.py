"""Collect anonymous usage counters for the REST dispatcher. No API credentials in output."""
import datetime
import json
import math
import os
from pathlib import Path
import http.client
import ssl
from urllib.parse import quote
import tempfile
import time

TARGET = Path('/run/sbi-rest-gateway-cpu/node-cpu.json')
TLS = Path('/var/lib/rancher/k3s/server/tls')


def cores(value):
    scale = {'n': 1e-9, 'u': 1e-6, 'm': 1e-3}
    unit = value[-1:]
    number = float(value[:-1] if unit in scale else value) * scale.get(unit, 1)
    if not math.isfinite(number) or number < 0:
        raise ValueError('invalid CPU quantity')
    return number


def sample(items, capacities, now):
    # Preserve the actual timestamp of the oldest measurement. Re-reading a
    # cached metrics-server response must never extend a lease.
    nodes = {}
    oldest = now
    for item in items:
        name = item['metadata']['name']
        if name not in capacities:
            continue
        if name in nodes:
            raise ValueError('duplicate node')
        stamp = datetime.datetime.fromisoformat(item['timestamp'].replace('Z', '+00:00'))
        if stamp.tzinfo is None:
            raise ValueError('missing timezone')
        ms = int(stamp.timestamp()*1000)
        if not 0 <= now-ms <= 30000:
            raise ValueError('stale measurement')
        oldest = min(oldest, ms)
        nodes[name] = round(min(100, 100*cores(item['usage']['cpu'])/capacities[name]), 2)
    if set(nodes) != set(capacities) or len(nodes) < 2:
        raise ValueError('incomplete measurement')
    return dict(time=oldest, nodes=nodes)


def fetch(conn, path):
    conn.request('GET', path, headers={'Accept':'application/json'})
    response = conn.getresponse()
    if response.status != 200:
        raise ValueError('metrics request failed')
    data = response.read(4194305)
    if len(data) > 4194304:
        raise ValueError('oversized response')
    page = json.loads(data)
    if page.get('metadata', {}).get('continue'):
        raise ValueError('partial list')
    return page['items']


def read_nodes(conn, cfg):
    namespace = quote(cfg['namespace'], safe='')
    selector = quote('kubernetes.io/service-name='+cfg['service'], safe='')
    slices = fetch(conn, '/apis/discovery.k8s.io/v1/namespaces/'+namespace+
                   '/endpointslices?labelSelector='+selector)
    names = {ep['nodeName'] for sl in slices for ep in sl.get('endpoints', [])
             if ep.get('nodeName') and ep.get('conditions', {}).get('ready') is True}
    if len(names) < 2:
        return None
    capacities = {node['metadata']['name']: cores(node['status']['capacity']['cpu'])
                  for node in fetch(conn, '/api/v1/nodes') if node['metadata']['name'] in names}
    if set(capacities) != names:
        raise ValueError('unknown node')
    items = fetch(conn, '/apis/metrics.k8s.io/v1beta1/nodes')
    return sample(items, capacities, int(time.time()*1000))


def collect():
    # Same local identity as k3s kubectl. Never hand credentials to the gateway.
    cfg = json.loads(Path('/etc/sbi-rest-gateway/project.json').read_bytes())
    ctx = ssl.create_default_context(cafile=str(TLS/'server-ca.crt'))
    ctx.load_cert_chain(TLS/'client-admin.crt', TLS/'client-admin.key')
    conn = http.client.HTTPSConnection('127.0.0.1', 6443, context=ctx, timeout=3)
    try:
        result = read_nodes(conn, cfg)
    finally:
        conn.close()
    if not result:
        return
    with tempfile.NamedTemporaryFile(dir=TARGET.parent, mode='w', delete=False) as f:
        json.dump(result, f, allow_nan=False)
        os.fchmod(f.fileno(), 0o640)
    os.replace(f.name, TARGET)


if __name__ == '__main__':
    try:
        collect()
    except (OSError, ValueError, IndexError, KeyError, TypeError, ArithmeticError, http.client.HTTPException) as exc:
        # Dispatcher expires old measurements independently, including on sampler failure.
        raise SystemExit('Node CPU metrics unavailable: '+type(exc).__name__)
