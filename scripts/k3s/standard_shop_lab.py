"""Docker-only storefront workload after strict primary failover and cache recovery."""
import base64
import hashlib
import hmac
import json
from pathlib import Path
import select
import subprocess
import time

import core_pg
import p8_control as lab
import standard_gateway
import standard_live
from compute import require

HERE = Path(__file__).resolve().parent
STAGES = [(16, 60), (32, 600), (64, 60), (32, 120, 800)]
CLIENT = 'sbi-cold-ssh:lab'


def credentials(call, record):
    key = base64.b64decode(json.loads(call('get', 'secret/shop-api', '-o', 'json'))['data']['PGRST_JWT_SECRET'])
    exp = int(time.time()) + 1500

    def encode(raw):
        return base64.urlsafe_b64encode(raw).rstrip(b'=')

    def part(**fields):
        return encode(json.dumps(fields, separators=(',', ':')).encode())

    def token(i):
        payload = part(alg='HS256', typ='JWT') + b'.' + part(
            role='authenticated', shop_run='sbi_shop_example', shop_user=i, exp=exp,
            sub='00000000-0000-4000-8000-%012d' % i)
        return (payload + b'.' + encode(hmac.digest(key, payload, 'sha256'))).decode()

    return dict(anon=standard_gateway.legacy_keys(call, record)[0], tokens=[token(i) for i in range(1000)])


def safety(sql, writer):
    state = json.loads(sql(writer, standard_live.SQL))
    require(state['writer'] and state['safe'] and state['copies'] == 1, 'synchronous writer not healthy')
    return state['lag_bytes']


def audit(sql, writer, standby, result):
    lab.wait(lambda: safety(sql, writer) == 0, 60)
    require(sql(standby, 'SELECT pg_is_in_recovery()') == 't', 'expected read-only standby')
    for node in (writer, standby):
        rows = sql(node, """SELECT id::text||':'||buyer::text||':'||product::text
                            FROM sbi_shop_example.orders WHERE id>100000 ORDER BY id""")
        require(result['count'] > 0 and len(rows.splitlines()) == result['count']
                and hashlib.sha256((rows+'\n').encode()).hexdigest() == result['digest'],
                'order reconciliation failed')
        require(sql(node, """SELECT count(*) FROM sbi_shop_example.products p LEFT JOIN
            (SELECT product,count(*) AS n FROM sbi_shop_example.orders WHERE id>100000 GROUP BY product) d
            ON d.product=p.id WHERE stock<>1000-coalesce(n,0)""") == '0', 'stock mismatch')
    require(result['ok'] and set(result['gates']) == {'a', 'b'}, 'client or gateway check failed')


def exercise(call, record, root, addr):
    state = record['evolution']['ha']['database']['failover']
    writer = state['primary']
    standby, = state['receiverNames']
    def sql(name, query):
        return core_pg.sql(call, name, 'supabase_admin', query)
    safety(sql, writer)
    sql(writer, (HERE / 'shop_fixture.sql').read_text())
    call('rollout', 'restart', 'deployment/shop-rest')
    call('rollout', 'status', 'deployment/shop-rest', '--timeout=90s')
    # Only share the witness network namespace for ClusterIP routing. Separate cgroups.
    layout = record['evolution']['ha']['identity']
    node = state['anchor']['name']
    controller = lab.docker('run', '--rm', '-d', '--pull=never', '--network',
                            'container:'+node, '--cap-drop=ALL', '--tmpfs','/etc/rancher/k3s',
                            '--entrypoint','sleep', CLIENT,'1500')
    try:
        start_watch(call, record, root, node, controller)
        def controller_usage():
            stat = lab.docker('exec',controller,'cat','/sys/fs/cgroup/cpu.stat')
            return int(dict(row.split() for row in stat.splitlines())['usage_usec'])
        before = controller_usage()
        started = time.monotonic()
        result = run_client(call, record, root, addr, layout, sql, writer, standby)
        print('controller mean cores', round((controller_usage()-before)/1e6/(time.monotonic()-started), 3),
              flush=True)
        lines = lab.docker('exec',controller,'cat','/tmp/watch').splitlines()
        print('controller checks', lines.count('watch'), 'blocked', sum('blocked' in l for l in lines), flush=True)
        print('blocked probes', sorted(set(l for l in lines if l.startswith('probe error '))), flush=True)
        samples = lab.docker('exec',controller,'cat','/tmp/usage').splitlines()
        intervals = [tuple(map(float,line.split())) for line in samples]
        for stage in result['windows']:
            window = [(t,cpu) for t,cpu in intervals if stage['start'] <= t < stage['start']+stage['elapsed']]
            if len(window) >= 2:
                print('controller stage', stage['concurrency'], stage.get('target_qps','open'),
                      round((window[-1][1]-window[0][1])/(window[-1][0]-window[0][0]), 3), flush=True)
        require(lines.count('watch') > 2 and lines[-1] == 'watch', 'controller stopped')
        probe_client = lab.docker('run','--rm','-d','--pull=never','--network',
                                   'container:'+layout['witness']['name'],'nginx:alpine','sleep','360')
        try:
            for path in (root/'crt', root/'auth'):
                copy_input(path, probe_client)
            repeat_failover(call, sql, state, result, probe_client, addr)
        finally:
            lab.docker('rm','-f',probe_client)
    finally:
        lab.docker('rm','-f',controller)


def run_client(call, record, root, addr, layout, sql, writer, standby):
    client = lab.docker('run', '--rm', '-d', '--pull=never', '--network',
                        'container:'+layout['witness']['name'], '--cap-drop=ALL',
                        '--entrypoint', 'sleep', CLIENT, '1500')
    try:
        for path in (root/'crt', HERE/'shop_client.py', HERE/'standard_shop_client.py'):
            copy_input(path, client)
        cfg = dict(credentials(call, record), addr=addr, stages=STAGES)
        print('starting HTTPS storefront', STAGES, flush=True)
        with subprocess.Popen(['docker','exec','-i',client,'python3','-Bu','/tmp/standard_shop_client.py'],
                              stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
                              bufsize=0) as proc:
            try:
                import io
                with io.BufferedWriter(proc.stdin) as stream:
                    stream.write(json.dumps(cfg).encode())
                deadline = time.monotonic()+sum(stage[1] for stage in STAGES)+90
                lag = []
                windows = []
                result = None
                while time.monotonic() < deadline:
                    if not select.select([proc.stdout], [], [], 10)[0]:
                        lag.append(safety(sql, writer))
                        continue
                    line = proc.stdout.readline()
                    if not line:
                        break
                    result = json.loads(line)
                    if 'concurrency' in result:
                        windows.append(result)
                    print(result, flush=True)
                require(proc.wait(timeout=5) == 0 and result and 'digest' in result, 'storefront client failed')
                print('synchronous samples',len(lag),'peak replay lag bytes',max(lag, default=0),flush=True)
            finally:
                if proc.poll() is None:
                    proc.kill()
        require(len(windows) == len(STAGES), 'incomplete stages')
        result['windows'] = windows
        audit(sql, writer, standby, result)
        print('verified synchronous primary and standby, order IDs, buyers, products and stock', flush=True)
        return result
    finally:
        lab.docker('rm', '-f', client)


def start_watch(call, record, root, node, controller):
    import starter_controller
    binding = starter_controller.bootstrap(call, record['evolution']['ha'])
    (root/'binding.json').write_text(json.dumps([binding, node]))
    install_watch(root, node, controller)
    lab.docker('exec','-d',controller,'sh','-ec',
               'python3 -Bu /tmp/scripts/k3s/standard_shop_watch.py </tmp/binding.json >/tmp/watch 2>&1')
    def ready():
        lines = lab.docker('exec',controller,'cat','/tmp/watch').splitlines()
        if any('Traceback' in s for s in lines):
            raise RuntimeError('controller startup failed: '+lines[-1].split(':')[0])
        if 'watch' in lines:
            print(*lines[:3], sep='\n', flush=True)
            return True
    lab.wait(ready, 50)


def read_probe(probe_client, addr):
    try:
        raw = lab.docker('exec',probe_client,'curl','--silent','--max-time','6','-i',
                         '--cacert','/tmp/crt','--resolve','shop.test:443:'+addr,'-H','@/tmp/auth',
                         'https://shop.test/rest/v1/starter_orders?order=id.desc&limit=1')
    except subprocess.CalledProcessError as exc:
        if exc.returncode in (28, 52, 56):
            return None, 'curl-'+str(exc.returncode)
        raise
    headers, _, body = raw.replace('\r','').partition('\n\n')
    status = int(headers.split()[1])
    if status in (502, 503, 504):
        return None, status
    require(status == 200 and json.loads(body) == [{'id':103}], 'stale or rejected read')
    gate, = [s.split(':',1)[1].strip() for s in headers.splitlines()
             if s.lower().startswith('x-gate:')]
    require(gate in ('a','b'), 'unknown gateway')
    return gate, status


def repeat_failover(call, sql, original, result, probe_client, addr):
    # Let the live paired controller handle a second failure after the load,
    # without driving transitions from the test or modifying its journal.
    start = time.monotonic()
    call('scale', 'deployment/'+original['primary'], '--replicas=0')
    previous = None
    while time.monotonic()-start < 240:
        obj = json.loads(call('get', 'secret/shop-controller', '-o', 'json'))
        current = json.loads(base64.b64decode(obj['data']['journal']))['record']['database']['failover']
        if current['phase'] != previous:
            previous = current['phase']
            print('paired failover', previous, round(time.monotonic()-start, 2), flush=True)
        if previous == 'watch' and current['generation'] == original['generation']+1 and current.get('armed'):
            require(current['primary'] == original['receiverNames'][0], 'unexpected primary')
            print('paired rearmed seconds', round(time.monotonic()-start, 2), flush=True)
            safety(sql, current['primary'])
            # Never retry this write. It uses the separate starter table so
            # the storefront digest stays comparable across both timelines.
            require(sql(current['primary'], 'INSERT INTO starter_orders VALUES (103) RETURNING id') == '103',
                    'unconfirmed synchronous write')
            print('confirmed new write seconds', round(time.monotonic()-start, 2), flush=True)
            lab.wait(lambda: sql(current['receiverNames'][0],
                     'SELECT count(*) FROM starter_orders WHERE pg_is_in_recovery()') == '103', 60)
            # Database promotion and REST readiness are separate milestones.
            # Probe a read only; never retry or mask an uncertain commit.
            attempts = 0
            recovered = set()
            while time.monotonic()-start < 240 and len(recovered) < 2:
                gate, status = read_probe(probe_client, addr)
                attempts += 1
                if gate is None:
                    print('REST pending', status, round(time.monotonic()-start, 2), flush=True)
                elif gate not in recovered:
                    recovered.add(gate)
                    print('confirmed HTTPS read', gate, round(time.monotonic()-start, 2),
                          'attempt', attempts, flush=True)
                if len(recovered) < 2:
                    time.sleep(.35)
            require(recovered == {'a','b'}, 'both gateway reads required')
            audit(sql, current['primary'], current['receiverNames'][0], result)
            print('post-failover order and stock audit passed', flush=True)
            return
        time.sleep(.5)
    raise RuntimeError('second failover timed out')


def install_watch(root, node, controller):
    import tarfile
    # Stream only lab credentials between containers, into a private tmpfs.
    for src, dest in [('/bin/k3s', '/usr/local/bin/kubectl'), ('/etc/rancher/k3s/k3s.yaml', '/etc/rancher/k3s/k3s.yaml')]:
        with subprocess.Popen(['docker','exec',node,'cat',src], stdout=subprocess.PIPE) as read:
            lab.docker('exec','-i',controller,'sh','-ec',
                       'umask 077; cat >"$1"; test -s "$1"', 'copy', dest, stdin=read.stdout)
            require(read.wait() == 0, 'controller file transfer failed')
    lab.docker('exec',controller,'chmod','700','/usr/local/bin/kubectl')
    copy_input(root/'binding.json', controller)
    with (root/'scripts.tar').open('w+b') as f:
        with tarfile.open(fileobj=f,mode='w') as archive:
            for path in HERE.glob('*.py'):
                archive.add(path, arcname="scripts/k3s/"+path.name)
        f.seek(0)
        lab.docker('exec','-i',controller,'tar','--no-same-owner','-C','/tmp','-xf','-',stdin=f)


def copy_input(path, container):
    # Host UID may differ from container UID. Keep all inputs owner-only
    # without relying on CAP_DAC_OVERRIDE or changing host permissions.
    with path.open('rb') as stream:
        lab.docker('exec', '-i', container, 'sh', '-ec', 'umask 077; cat >"/tmp/$1"',
                   'copy', path.name, stdin=stream)
