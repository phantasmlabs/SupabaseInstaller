"""Docker-only client. Run inside an isolated Linux container with the extracted release."""
import contextlib
import http.cookiejar
import json
import os
from pathlib import Path
import secrets
import socketserver
import subprocess
import sys
import threading
import time
from types import SimpleNamespace
import urllib.error
import urllib.request

ROOT = Path('/opt/sbi')
sys.path.insert(0, str(ROOT/'scripts/k3s'))
import cluster_join
import project_servers
import ssh_deploy
import standard_manager_install


def main(info):
    os.umask(0o077)
    state = Path('/run/lab')
    state.mkdir()
    control = state/'control.sock'
    record = info['record']
    inputs = info['inputs']
    def read(action, ref, *_):
        assert action=='get'
        return json.dumps(inputs[ref]).encode()
    env = standard_manager_install.prepare(read, record, state/'cfg', state, str(control), api='https://shop.test')
    offline = ROOT/'offline-amd64'
    cfg = SimpleNamespace(cluster=record['identity']['cluster'], namespace=record['namespace'],
        operation=record['operation'], namespace_uid=record['identity']['namespaceUID'], project=record['name'],
        server=record['identity']['db']['ip'], state=state, runtime=state, guard_socket='docker',
        digest=(ROOT/'digest').read_text().strip(), bundle=offline, ess=False)
    cfg.excluded = {cfg.server}
    lock = threading.Lock()

    def exchange(action, **fields):
        with lock:
            print(json.dumps(dict(action=action,**fields)),file=sys.__stdout__,flush=True)
            return json.loads(sys.stdin.readline())

    def guard(args, action, **kw):
        if action not in ('starterPreview','starterJoin'):
            return exchange(action, **kw)
        target = kw['target']
        role = target['role']
        assert target['host']==info['targets'][role]['host'] and kw['digest']==cfg.digest
        with ssh_deploy.connect(target, kw['key'], state) as run:
            name = run('hostname')
            assert name == info['targets'][role]['name']
            if action == 'starterPreview':
                return dict(hostname=name,report={})
            assert name == kw['hostname']
            archive = Path('/payloads')/(role+'.tar')
            with archive.open('rb') as stream:
                actual = run('sha256sum',stdin=stream,timeout=400)
            assert actual.split()[0]==archive.with_suffix('.sha256').read_text()
        return exchange('launch',role=role)

    cluster_join._guard = guard
    with socketserver.UnixStreamServer(str(control),project_servers.Handler) as server:
        server.console = project_servers.Console(cfg)
        threading.Thread(target=server.serve_forever,daemon=True).start()
        app = subprocess.Popen([str(ROOT/'bin/manager')],env=dict(os.environ,**env),
                               stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL)
        try:
            session(env['PUBLIC_ORIGIN'],record,info['targets'],app)
        finally:
            app.terminate()
            app.wait(timeout=15)
            server.shutdown()
    assert 'PRIVATE KEY' not in (state/'join.json').read_text()


def session(origin,record,peers,app):
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}),
                                         urllib.request.HTTPCookieProcessor(http.cookiejar.CookieJar()))
    headers = {'Origin':origin,'Content-Type':'application/json'}
    def request(path, data=None, raw=False):
        req = urllib.request.Request(origin+path,headers=headers,
                                     data=json.dumps(data).encode() if data is not None else None)
        with opener.open(req,timeout=600) as response:
            body = response.read()
            return body if raw else json.loads(body or b'{}')
    for _ in range(100):
        assert app.poll() is None, 'Manager exited before setup'
        try:
            request('/health/live')
            break
        except urllib.error.URLError:
            time.sleep(.2)
    assert b'<html' in request('/',raw=True).lower()
    request('/health/ready')
    account = dict(username='sbiadmin',password=secrets.token_urlsafe(28)+'A1!')
    request('/api/setup',account)
    headers['X-CSRF-Token'] = request('/api/session',account)['csrfToken']
    url='/api/projects/ha.k3s-'+record['operation']+'/servers'
    assert request(url)['starter']['phase']=='single'
    print('Manager setup, login, UI, project and socket readiness verified',file=sys.stderr,flush=True)
    targets=[]
    for role in ('mixed','witness'):
        peer=peers[role]
        targets.append(dict(role=role,host=peer['host'],user='root',port=22,
                            privateKey=peer['key'],fingerprint=peer['fingerprint']))
    plan = request(url,dict(action='haPlan',targets=targets))
    assert 'PRIVATE KEY' not in json.dumps(plan)
    assert [h['role'] for h in plan['haPlan']['targets']]==['mixed','witness']
    assert request(url,dict(action='haApply',targets=targets,approval=plan['haPlan']['approval']))['phase']=='joining'
    latest = None
    for _ in range(900):
        time.sleep(2)
        result = request(url)
        if result.get('haStage')!=latest:
            latest = result.get('haStage')
            print('Manager stage',latest,file=sys.stderr,flush=True)
        if result['phase']!='joining':
            assert result['phase']=='joined' and latest=='complete', result.get('error','join failed')
            assert len(result['nodes'])==3 and result['starter']['entry']['phase']=='ready'
            return
    raise TimeoutError('Manager did not complete')


if __name__=='__main__':
    with contextlib.redirect_stdout(sys.stderr):
        main(json.loads(sys.stdin.readline()))
