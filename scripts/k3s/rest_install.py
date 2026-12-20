"""Stage the V3 REST dispatcher without switching Nginx. Run as root on a bound host."""
import argparse
import grp
import json
import os
from pathlib import Path
import pwd
import re
import subprocess
import tempfile

ROOT = Path('/usr/local/lib/sbi/rest-gateway')
CONF = Path('/etc/sbi-rest-gateway')
SYSTEM = Path('/etc/systemd/system')
ACCOUNT = 'sbi-rest-gateway'
K3S = '/usr/local/bin/k3s'


def write(path, data, private=False):
    with tempfile.NamedTemporaryFile(dir=path.parent, delete=False) as f:
        f.write(data if isinstance(data, bytes) else data.encode())
        if private:
            os.fchown(f.fileno(), 0, grp.getgrnam(ACCOUNT).gr_gid)
        os.fchmod(f.fileno(), 0o640 if private else 0o644)
    os.replace(f.name, path)


def objects(config):
    ns = config['namespace']
    label = {'supabase-manager.io/elastic-install': config['operation']}
    meta = dict(namespace=ns, name=ACCOUNT, annotations=label)
    role = dict(apiGroup='rbac.authorization.k8s.io', kind='Role', name=ACCOUNT)
    return [
        dict(apiVersion='v1', kind='ServiceAccount', metadata=meta, automountServiceAccountToken=False),
        dict(apiVersion='rbac.authorization.k8s.io/v1', kind='Role', metadata=meta, rules=[
            dict(apiGroups=[''], resources=['services'], resourceNames=[config['service']], verbs=['get']),
            dict(apiGroups=['discovery.k8s.io'], resources=['endpointslices'], verbs=['list'])]),
        dict(apiVersion='rbac.authorization.k8s.io/v1', kind='RoleBinding', metadata=meta,
             roleRef=role, subjects=[dict(kind='ServiceAccount', name=ACCOUNT, namespace=ns)])]


def rotate():
    cfg = json.loads((CONF/'project.json').read_bytes())
    token = subprocess.check_output([K3S,'kubectl','-n',cfg['namespace'],'create','token',ACCOUNT,
                                     '--duration=1h'], timeout=20)
    if token.count(b'.') != 2:
        raise ValueError('invalid token')
    write(CONF/'token', token, True)


def cpu_units():
    write(ROOT/'rest_cpu.py', Path(__file__).with_name('rest_cpu.py').read_bytes())
    write(SYSTEM/(ACCOUNT+'-cpu.service'), f"""[Unit]
After=k3s.service {ACCOUNT}.service
ConditionPathExists=/run/{ACCOUNT}/stats.json
[Service]
Type=oneshot
ExecStart=/usr/bin/python3 -IB {ROOT}/rest_cpu.py
Environment=HOME=/tmp
ProtectSystem=strict
Group={ACCOUNT}
RuntimeDirectory={ACCOUNT}-cpu
RuntimeDirectoryMode=0750
RuntimeDirectoryPreserve=yes
PrivateTmp=yes
ProtectHome=yes
NoNewPrivileges=yes
CapabilityBoundingSet=
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX
TimeoutStartSec=15
""")
    write(SYSTEM/(ACCOUNT+'-cpu.timer'),f"""[Timer]
OnActiveSec=3s
OnUnitActiveSec=10s
AccuracySec=1s
[Install]
WantedBy=timers.target
""")


def install(port, offload_node=None):
    if offload_node is not None and (len(offload_node) > 253 or not all(
            re.fullmatch(r'[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?', part)
            for part in offload_node.split('.'))):
        raise ValueError('invalid Kubernetes node name')
    binding = json.loads(Path('/etc/sbi/manager/binding').read_bytes())
    ns, name, op = (binding[k] for k in ('namespace','name','operation'))
    if not (re.fullmatch('[a-f0-9]{32}',op) and all(re.fullmatch('[a-z][a-z0-9-]{0,55}',v)
            for v in (ns,name)) and 1024 <= port <= 65535):
        raise ValueError('invalid binding')
    prefix = [K3S,'kubectl','-n',ns]
    def get(resource):
        return json.loads(subprocess.check_output(prefix+['get',resource,'-o','json'],timeout=15))
    service = name+'-rest'
    svc = get('service/'+service)
    dep = get('deployment/'+service)
    owner = 'supabase-manager.io/elastic-install'
    if any(obj['metadata']['annotations'].get(owner) != op for obj in (dep,svc)):
        raise ValueError('incorrect installation')
    pool, = [int(v['value']) for c in dep['spec']['template']['spec']['containers'] if c['name']=='rest'
             for v in c['env'] if v['name']=='PGRST_DB_POOL']
    config = dict(namespace=ns,service=service,operation=op,uid=svc['metadata']['uid'],port=port,poolSize=pool)
    if (CONF/'project.json').exists() and json.loads((CONF/'project.json').read_bytes()) != config:
        raise ValueError('existing service differs, review binding')
    for item in objects(config):
        res = item['kind'].lower()+'/'+ACCOUNT
        prev = subprocess.check_output(prefix+['get',res,'--ignore-not-found','-o','json'])
        if prev and json.loads(prev)['metadata'].get('annotations',{}).get(owner) != op:
            raise ValueError('existing RBAC identity belongs to another project')
    try:
        user = pwd.getpwnam(ACCOUNT)
        if user.pw_uid == 0 or user.pw_shell != '/usr/sbin/nologin' or user.pw_dir != '/nonexistent':
            raise ValueError('existing system account')
    except KeyError:
        subprocess.run(['useradd','-r','-U','-M','-d','/nonexistent','-s','/usr/sbin/nologin',ACCOUNT],check=True)
    ROOT.mkdir(mode=0o755,parents=True,exist_ok=True)
    CONF.mkdir(mode=0o750,parents=True,exist_ok=True)
    os.chown(CONF,0,grp.getgrnam(ACCOUNT).gr_gid)
    ROOT.chmod(0o755)
    CONF.chmod(0o750)
    for file in ('rest_install.py','rest_gateway.cjs','rest_dispatch.cjs','rest_proxy.cjs',
                 'shop_endpoints.cjs','rest_ingress.py','v3_auth_gateway.py'):
        write(ROOT/file, Path(__file__).with_name(file).read_bytes())
    write(CONF/'project.json',json.dumps(config),True)
    write(CONF/'ca.crt',Path('/var/lib/rancher/k3s/server/tls/server-ca.crt').read_bytes(),True)
    subprocess.run(prefix+['apply','-f','-'],input=json.dumps(dict(apiVersion='v1',kind='List',
                   items=objects(config))).encode(),check=True)
    write(SYSTEM/(ACCOUNT+'-token.service'), f"""[Unit]
After=k3s.service
[Service]
Type=oneshot
Restart=on-failure
RestartSec=20s
ExecStart=/usr/bin/python3 -IB {ROOT}/rest_install.py --rotate
""")
    write(SYSTEM/(ACCOUNT+'-token.timer'),f"""[Timer]
OnBootSec=20s
OnUnitActiveSec=15min
AccuracySec=30s
[Install]
WantedBy=timers.target
""")
    write(SYSTEM/(ACCOUNT+'.service'), f"""[Unit]
After=k3s.service network-online.target {ACCOUNT}-token.service
Wants=k3s.service {ACCOUNT}-token.service
[Service]
User={ACCOUNT}
Group={ACCOUNT}
RuntimeDirectory={ACCOUNT}
RuntimeDirectoryMode=0700
ExecStart=/usr/bin/node {ROOT}/rest_gateway.cjs {CONF}
Restart=always
RestartSec=2
TimeoutStopSec=70
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
NoNewPrivileges=yes
CapabilityBoundingSet=
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX
[Install]
WantedBy=multi-user.target
""")
    if offload_node:
        cpu_units()
        drop = SYSTEM/(ACCOUNT+'.service.d')
        drop.mkdir(exist_ok=True)
        write(drop/'60-offload.conf', f'[Service]\nEnvironment=SBI_REST_OFFLOAD_NODE={offload_node}\n')
    rotate()
    subprocess.run(['systemctl','daemon-reload'],check=True)
    subprocess.run(['systemctl','enable','--now',ACCOUNT+'-token.timer',ACCOUNT+'.service'],check=True)
    if offload_node:
        subprocess.run(['systemctl','enable','--now',ACCOUNT+'-cpu.timer'],check=True)
    print('Staged. Check /run/sbi-rest-gateway/stats.json before switching ingress.')


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--port',type=int,default=18762)
    parser.add_argument('--rotate',action='store_true')
    parser.add_argument('--offload-node', help='Enable node CPU scheduling with this anchor node')
    args=parser.parse_args()
    rotate() if args.rotate else install(args.port, args.offload_node)
