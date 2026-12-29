"""Read-only anchor checks and compensating actions for local enrollment services."""
from contextlib import contextmanager
import ipaddress
import json
import os
from pathlib import Path
import platform
import re
import shutil
import socket
import stat
import subprocess
import tempfile

import worker_space as space
from bundle import require

DIRECT = Path("/opt/sbi/offline-amd64")
UNITS = ("sbi-project-guard.socket", "sbi-project-servers.service")
PRIVATE = tuple(map(ipaddress.IPv4Network, ("10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16")))


def private_interfaces(links):
    return [item['local'] for link in links if 'UP' in link['flags'] and 'LOOPBACK' not in link['flags']
            for item in link['addr_info'] if item.get('scope') == 'global'
            and any(ipaddress.IPv4Interface(f"{item['local']}/{item['prefixlen']}").network.subnet_of(net)
                    for net in PRIVATE)]


def storage(directory, imported):
    # The local release is already on disk. Only budget additional copies.
    if imported:
        phases = {'reuse': {}}
    else:
        phases = space.measure(directory)['phases']
        del phases['transfer']
    size = sum(p.stat().st_size for p in directory.iterdir())
    for row in phases.values():
        row[space.OPT] = 0 if directory == DIRECT else size
        row['/var/lib/sbi/elastic-pg'] = space.GiB
    report = space.probe(lambda script: subprocess.check_output(
        ['bash','-ec',script],timeout=10),dict(phases=phases))
    return dict(peakMiB=report['peakBytes']//space.MiB,warning=report['warning'].replace('worker','anchor'))


def inspect(args, current):
    require(platform.machine() in ('x86_64','amd64'), 'standard release requires Linux amd64')
    require(Path('/run/systemd/system').is_dir(), 'systemd is required')
    tools = 'ip flock systemctl sha256sum install timeout openssl ssh ssh-keyscan ssh-keygen useradd groupadd runuser'
    missing = [tool for tool in tools.split() if not shutil.which(tool)]
    require(not missing, 'missing commands: '+', '.join(missing))
    name = socket.gethostname().lower()
    require(re.fullmatch('[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?', name), 'set a DNS label hostname')
    addresses = private_interfaces(json.loads(subprocess.check_output(['ip','-j','-4','addr'],timeout=10)))
    require(addresses, 'no active private IPv4 subnet available for enrollment')
    if current:
        ident = current['identity']
        require(current['name']==args.project and current['namespace']==args.namespace
                and ident.get('single') and ident['db']['name']==name and ident['db']['ip'] in addresses
                and ident['origin']==args.project_origin, 'existing project or anchor identity changed')
    state = Path(space.STATE)
    marker = state/'identity'
    if marker.exists():
        require(marker.resolve()==marker and marker.read_text().splitlines()==
                ['init', args.digest, '', name, 'starter-v1'], 'existing K3s host identity or release differs')
    elif not current:
        for path in ('/usr/local/bin/k3s', space.DATA, '/etc/rancher/k3s', '/etc/rancher/node',
                     '/etc/systemd/system/k3s.service','/etc/systemd/system/k3s-agent.service'):
            require(not os.path.lexists(path), 'unmanaged K3s installation at '+path)
        for port in (10250,6444,6443,2379,2380):
            try:
                with socket.socket() as s:
                    s.bind(('',port))
            except OSError as exc:
                raise ValueError(f'K3s port unavailable: {port}') from exc
    if current or (state/'ready').exists():
        require(Path(space.DATA,'server/db/etcd/member').is_dir() and Path(space.DATA,'server/token').is_file(),
                'embedded etcd data missing; restore before continuing')
    if args.bundle == DIRECT:
        for path in (DIRECT, *DIRECT.iterdir()):
            info = path.lstat()
            require(path.resolve()==path and info.st_uid==0 and not info.st_mode & 0o022
                    and info.st_mode & 0o004 and (not path.is_dir() or info.st_mode & 1),
                    'offline-amd64 must be root-owned, readable and protected against modification')
    ram = int(re.search(r'^MemTotal:\s+(\d+)', Path('/proc/meminfo').read_text(),re.M)[1])//1024
    cpus = len(os.sched_getaffinity(0))
    return dict(node=name, cpus=cpus, memoryMiB=ram, privateAddresses=addresses,
                recommendedCapacity=cpus>=2 and ram>=3200,
                disk=storage(args.bundle, bool(current or (state/'installed').exists())))


def unit_state(unit):
    # A first install has no unit file yet. Distinguish a missing unit from
    # a failed connection to the system bus before touching any configuration.
    reply = subprocess.run(['systemctl','show','-p','LoadState','-p','ActiveState',
                            '-p','UnitFileState',unit],stdout=subprocess.PIPE,timeout=15,text=True)
    info = dict(line.split('=',1) for line in reply.stdout.splitlines())
    if info.get('LoadState') == 'not-found':
        return False, False
    reply.check_returncode()
    require(info['ActiveState'] in ('active','inactive','failed') and
            info.get('UnitFileState','') in ('','enabled','disabled'), 'unexpected service state for '+unit)
    return info['ActiveState']=='active', info.get('UnitFileState')=='enabled'


def snapshot(path):
    if not os.path.lexists(path):
        require(path.resolve()==path,'unexpected configuration symlink')
        return None
    info = path.lstat()
    require(path.resolve()==path and stat.S_ISREG(info.st_mode) and info.st_uid==os.geteuid()
            and not info.st_mode & 0o022 and info.st_size<=1024*1024, 'untrusted service file: '+str(path))
    return path.read_bytes(), stat.S_IMODE(info.st_mode), info.st_gid


def restore(path, previous):
    if snapshot(path)==previous:
        return
    if previous is None:
        path.unlink()
        return
    body, mode, group = previous
    with tempfile.NamedTemporaryFile(dir=path.parent,delete=False) as tmp:
        tmp.write(body)
        os.fchown(tmp.fileno(),-1,group)
        os.fchmod(tmp.fileno(),mode)
    os.replace(tmp.name,path)


@contextmanager
def enrollment(config, system):
    paths = [config/'join.env', config.parent/'starter-join.json',
             *(system/name for name in (*UNITS,'sbi-project-guard@.service','sbi-starter-ha@.service','sbi-mixed-capacity@.service')),
             system/'sbi-project-guard@.service.d/starter.conf']
    originals = {p:snapshot(p) for p in paths}
    before = {name:unit_state(name) for name in UNITS}
    try:
        yield
    except BaseException:
        failures = []
        def attempt(label, fn, *args):
            try:
                fn(*args)
            except Exception:
                failures.append(label)
        def control(*args):
            subprocess.run(['systemctl',*args],check=True,timeout=60)
        for unit in reversed(UNITS):
            was_active, was_enabled = before[unit]
            try:
                active, enabled = unit_state(unit)
            except Exception:
                failures.append(unit)
                continue
            if active and not was_active:
                attempt(unit,control,'stop',unit)
            if enabled and not was_enabled:
                attempt(unit,control,'disable',unit)
        for path, original in originals.items():
            attempt(str(path),restore,path,original)
        attempt('daemon-reload',control,'daemon-reload')
        if failures:
            raise RuntimeError('incomplete enrollment rollback; inspect '+', '.join(failures))
        raise
