"""Single-project V3 onboarding over a fingerprint-pinned, transient SSH session."""
import argparse
import base64
from contextlib import contextmanager
import fcntl
import hashlib
import ipaddress
import json
import os
from pathlib import Path
import re
import secrets
import shlex
import socket
import socketserver
import stat
import subprocess
import sys
import tarfile
import tempfile
import threading
import time
from urllib.parse import urlsplit

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
import aliyun_boot
import aliyun_host
import aliyun_ops
import bundle
import elastic_services

NAME = r'[a-z][a-z0-9-]{0,18}[a-z0-9]'
FINGERPRINT = r'SHA256:[A-Za-z0-9+/]{43}'
S3 = dict(endpoint='GLOBAL_S3_ENDPOINT', bucket='GLOBAL_S3_BUCKET', region='REGION',
          accessKeyId='AWS_ACCESS_KEY_ID', secretAccessKey='AWS_SECRET_ACCESS_KEY')
TARGET = {'host','port','name','user','origin','fingerprint'}
STORAGE = Path('/etc/sbi/ssh-deploy')
HEADER = aliyun_boot.HEADER
CLEAN = """
test "$(id -u)" = 0 || exit 90
test "$(uname -m)" = x86_64 || exit 91
test -d /run/systemd/system || exit 91
. /etc/os-release
test "$ID" = ubuntu || exit 91
for cmd in ip ss curl python3 openssl tar flock sha256sum systemctl; do command -v "$cmd" >/dev/null || exit 92; done
for f in /opt/sbi /etc/rancher /var/lib/rancher /var/lib/supabase-manager-k3s /usr/local/bin/k3s \
         /etc/kubernetes /var/lib/kubelet /etc/sbi /var/lib/sbi /opt/supabase-manager; do
  test ! -e "$f" && test ! -L "$f" || exit 93
done
if command -v k3s >/dev/null; then exit 93; fi
python3 -I -B - <<'CHECK' || exit 96
""" + (HERE/'aliyun_preflight.py').read_text() + "\nCHECK\n"


# A new, full project includes its own database and monitoring.
# Worker checks use the derived bundle and the destination mount layout.
FULL_SPACE = 'test "$(df --output=avail -k /opt | tail -1)" -ge 20971520 || exit 94\n'


class Rejected(ValueError):
    pass


class CheckFailure(Rejected):
    """Only fixed diagnostic strings may cross the Manager socket."""


CHECKS = {
    90: "Use root or a user with passwordless sudo.",
    91: "This worker requires Ubuntu x86_64 with systemd.",
    92: "Install ip, ss, curl, Python 3, OpenSSL, tar, flock, sha256sum and systemctl on the worker.",
    93: "Existing K3s, Kubernetes or installer files found. Choose a clean server. No files were removed.",
    94: "Free at least 20 GiB on the project filesystem containing /opt.",
    95: "A full V3 project needs at least 3 GiB of physical memory.",
    99: "Cannot verify host memory. Check MemTotal and MemAvailable in /proc/meminfo.",
    96: "Check Docker, host network and K3s conflicts including ports, bind mounts and the 10.42/16 and 10.43/16 networks.",
}


def require(ok, message='Invalid deployment request'):
    if not ok:
        raise Rejected(message)


def destination(host, port, excluded):
    require(isinstance(host,str) and type(port) is int and 1<=port<=65535)
    ip=ipaddress.IPv4Address(host)
    allowed=ip.is_global or any(ip in ipaddress.ip_network(c) for c in ('10.0.0.0/8','172.16.0.0/12','192.168.0.0/16'))
    require(allowed and not ip.is_multicast and not ip.is_reserved and host not in excluded
            and host not in ('168.63.129.16','100.100.100.200','192.0.0.192','192.0.0.193'),
            'Use an eligible remote IPv4 address')


def scan(host, port):
    output=subprocess.run(['ssh-keyscan','-4','-T','5','-p',str(port),'-t','ed25519',host],
                          stdin=subprocess.DEVNULL, capture_output=True, timeout=8).stdout
    label=host if port==22 else f'[{host}]:{port}'
    fields=b' '.join(line for line in output.splitlines() if not line.startswith(b'#')).split()
    require(len(fields)==3 and fields[:2]==[label.encode(),b'ssh-ed25519'],'Cannot verify an Ed25519 SSH host key')
    raw=base64.b64decode(fields[2],validate=True)
    require(len(raw)==51 and raw.startswith(b'\x00\x00\x00\x0bssh-ed25519\x00\x00\x00\x20'))
    return 'SHA256:'+base64.b64encode(hashlib.sha256(raw).digest()).decode().rstrip('='), b' '.join(fields)+b'\n'


def storage(name, data):
    if data is None:
        path=STORAGE/name/'s3'
        require(path.resolve()==path and path.is_dir(),'Configure project S3 storage or supply a dedicated bucket')
        return elastic_services.shared_files(path)
    require(type(data) is dict and data.keys()==S3.keys() and all(
        type(v) is str and 0<len(v)<=4096 and not re.search(r'[\x00-\x20]',v) for v in data.values()))
    require(re.fullmatch(r'https://[A-Za-z0-9.-]+(:[0-9]+)?',data['endpoint'])
            and urlsplit(data['endpoint']).port!=0 and re.fullmatch(r'[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]',data['bucket'])
            and re.fullmatch(r'[a-z0-9][a-z0-9-]{0,61}',data['region']),'Invalid S3 configuration')
    return {S3[k]:base64.b64encode(v.encode()).decode() for k,v in data.items()}


@contextmanager
def connect(target, key, runtime):
    fp, public=scan(target['host'],target['port'])
    if not secrets.compare_digest(fp,target['fingerprint']):
        raise CheckFailure("SSH host fingerprint changed. Go back and verify the new fingerprint independently.")
    require(isinstance(key,str) and 64<len(key)<32768 and key.startswith('-----BEGIN ') and 'PRIVATE KEY-----' in key)
    with tempfile.TemporaryDirectory(dir=runtime) as tmp:
        directory=Path(tmp)
        known=directory/'known_hosts'
        known.write_bytes(public)
        # Use an anonymous, RAM-backed file. It disappears on process exit even after SIGKILL.
        fd=os.memfd_create('sbi-ssh')
        try:
            os.fchmod(fd,0o600)
            os.write(fd,key.strip().replace('\r\n','\n').encode()+b'\n')
            os.lseek(fd,0,0)
            identity=f'/proc/{os.getpid()}/fd/{fd}'
            args=['ssh','-F','/dev/null','-T','-i',identity,'-p',str(target['port'])]
            for opt in ('BatchMode=yes','IdentitiesOnly=yes','IdentityAgent=none','PasswordAuthentication=no',
                        'StrictHostKeyChecking=yes','HostKeyAlgorithms=ssh-ed25519','GlobalKnownHostsFile=/dev/null',
                        'UserKnownHostsFile='+str(known),'ConnectTimeout=8','ServerAliveInterval=20',
                        'ForwardAgent=no','ClearAllForwardings=yes','LogLevel=ERROR'):
                args.extend(['-o',opt])
            args.append(target['user']+'@'+target['host'])
            def run(script, timeout=40, stdin=None, data=None, *, v3_install=False):
                prefix=[] if target['user']=='root' else ['sudo','-n','--']
                command=shlex.join(prefix+['/bin/bash','-c',HEADER+script])
                p=subprocess.run(args+[command],stdin=stdin,input=data,timeout=timeout,
                                 stdout=subprocess.PIPE,stderr=subprocess.DEVNULL)
                if p.returncode == 255:
                    # Never relay SSH stderr. Distinguish a malformed/encrypted
                    # PEM from a valid key rejected by the remote login.
                    check = subprocess.run(["ssh-keygen","-y","-P","","-f",identity],
                                           stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL,
                                           stderr=subprocess.DEVNULL, timeout=5)
                    if check.returncode:
                        raise CheckFailure("Cannot read this private key. Choose the original unencrypted PEM or OpenSSH private key.")
                    raise CheckFailure("SSH login or transport failed. Verify the SSH user, matching private key and whether the bound key is active on the instance.")
                if script.startswith(CLEAN) and p.returncode:
                    if p.returncode in MEMORY_CODES:
                        raise CheckFailure(memory_error(p.returncode, p.stdout))
                    if p.returncode in CHECKS:
                        raise CheckFailure(CHECKS[p.returncode])
                    if prefix and p.returncode == 1:
                        raise CheckFailure(CHECKS[90])
                if v3_install and p.returncode in aliyun_host.FAILURES:
                    raise aliyun_host.DeploymentFailure(p.returncode)
                require(p.returncode==0 and len(p.stdout)<65536,
                        'SSH request failed. Check login, sudo, host readiness and deployment state.')
                return p.stdout.decode().strip()
            yield run
        finally:
            os.close(fd)


# (diagnostic exit, display name, minimum MemTotal MiB, minimum MemAvailable MiB).
# A small app worker reserves 128 + 256 MiB for REST and Functions, 384 MiB
# for the agent/runtime and 256 MiB for rollout and kubelet headroom. Leave
# room for Ubuntu on a nominal 2 GiB machine. Never count swap as RAM.
MEMORY = {
    "worker": (100, "App worker", 1536, 1024),
    "standby": (101, "DB standby", 1750, 1280),
    "witness": (102, "Witness", 800, 512),
    "mixed": (103, "Mixed node", 3072, 2304),
}
# Compact mixed needs 976 MiB in pod requests (512+32+48+128+256),
# 576 MiB in node reservations and 100 MiB of kubelet eviction headroom.
# Round the 1652 MiB floor up. Volatile MemAvailable is advisory on this profile.
SMALL_MIXED = (104, "Compact mixed node", 1664, 0)
MEMORY_CODES = {row[0]: row[1:] for row in (*MEMORY.values(), SMALL_MIXED)}


def memory_error(code, raw):
    # SSH output is untrusted. Only bounded numeric measurements may reach Manager.
    match = re.fullmatch(rb"RAM ([0-9]{1,12}) ([0-9]{1,12})\n?", raw)
    if not match:
        return CHECKS[99]
    total, available = (int(n) // 1024 for n in match.groups())
    label, minimum, budget = MEMORY_CODES[code]
    if available > total or not total or (total >= minimum and available >= budget):
        return CHECKS[99]
    if code == SMALL_MIXED[0]:
        return f"{label} needs {minimum} MiB total RAM. Detected {total} MiB. Choose a larger host."
    advice = ("Choose a larger host." if total < minimum
              else f"Free {budget - available} MiB of RAM and retry.")
    return (f"{label} needs {minimum} MiB total and {budget} MiB available RAM. "
            f"Detected {total} MiB total, {available} MiB available. {advice}")


def memory_check(role, *, warn=False):
    code, _, minimum, budget = MEMORY[role]
    small = ""
    if role == "mixed":
        small_code, _, small_min, _ = SMALL_MIXED
        advisory = 'if (a+0<1179648) print "LOW_RAM"' if warn else ""
        small = """if (t+0<%d) {
    if (t+0<%d) { print "RAM", t, a; exit %d }
    %s
    exit 0
  }""" % (minimum*1024, small_min*1024, small_code, advisory)
    # Preserve stdin for the following binary transfer. Missing / malformed
    # counters fail closed instead of falling back to MemFree or swap.
    return """awk '
/^MemTotal:/ { nt++; t=$2; if (NF!=3 || $3!="kB" || $2!~/^[0-9]+$/) bad=1 }
/^MemAvailable:/ { na++; a=$2; if (NF!=3 || $3!="kB" || $2!~/^[0-9]+$/) bad=1 }
END {
  if (bad || nt!=1 || na!=1 || t+0<=0 || a+0>t+0) exit 99
  %s
  if (t+0<%d || a+0<%d) { print "RAM", t, a; exit %d }
}' /proc/meminfo || exit $?
""" % (small, minimum * 1024, budget * 1024, code)


def checks(worker, role):
    if worker:
        return CLEAN + memory_check(role)
    return CLEAN + """test "$(awk '/^MemTotal:/{print $2}' /proc/meminfo)" -ge 3145728 || exit 95
""" + FULL_SPACE


def preflight(run, *, worker=False, role="worker", report=None):
    advisory = worker and role=="mixed" and report is not None
    check = CLEAN + memory_check(role,warn=True) if advisory else checks(worker,role)
    hostname=run(check+'hostname | tr A-Z a-z')
    if advisory and hostname.startswith("LOW_RAM\n"):
        hostname=hostname.removeprefix("LOW_RAM\n")
        report["warning"]="Low available RAM. Free memory before joining to avoid database or application interruptions."
    if not re.fullmatch(r'[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?',hostname):
        raise CheckFailure("Check the OS hostname. Use up to 63 letters, digits or internal hyphens, and remove any SSH login banner from command output.")
    return hostname


def package(args):
    import elastic_pg, v3_pool, v3_metrics, workloads
    bundle.verify(args)
    tags = args.bundle/"workloads.tar"
    images=bundle.check_workloads(tags,"amd64") if tags.exists() else set()
    expected=set(elastic_services.IMAGES.values())|{elastic_pg.IMAGE,v3_pool.IMAGE,v3_metrics.PROMETHEUS,
                                                   workloads.REST_IMAGE,workloads.FUNCTIONS_IMAGE}
    if getattr(args, "worker", False):
        import worker_bundle
        require(images == worker_bundle.select(getattr(args,"role","worker"), images), "Unexpected worker images")
    else:
        require(expected<={tag.removeprefix('docker.io/') for tag in images},'Incomplete offline V3 images')
    aliyun_boot.supabase_sql.read()
    archive=args.state/'payload.tmp'
    with tarfile.open(archive,'w') as tar:
        for path in aliyun_boot.sources():
            require(path.is_file() and not path.is_symlink(),'Missing V3 installation source')
            tar.add(path,str(path.relative_to(HERE.parent.parent)),recursive=False)
        for name in sorted(bundle.assets('amd64')|{'manifest.json'}|({'workloads.tar'} if images else set())):
            tar.add(args.bundle/name,'offline/'+name,recursive=False)
    return archive


def check_space(run, measurement, size=None):
    import worker_space
    try:
        if size and size > measurement["payloadBytes"]:
            raise CheckFailure("Worker package changed. Preview the installation again.")
        return worker_space.probe(run, measurement)
    except worker_space.SpaceError as exc:
        raise CheckFailure(str(exc)) from exc


def stage(args, run, hostname):
    worker = getattr(args, "worker", False)
    role = getattr(args,"role","worker")
    require(preflight(run,worker=worker,role=role)==hostname,'Target hostname changed')
    archive=package(args)
    try:
        checksum=bundle.transfer(archive)
        if worker:
            check_space(run, args.measurement, archive.stat().st_size)
        script=checks(worker,role)+f"""
exec 9>/run/sbi-install.lock
flock -n 9
d=$(mktemp -d /opt/.sbi.XXXXXXXX)
trap 'rm -rf -- "$d"' EXIT
cat > "$d/payload"
echo "{checksum}  $d/payload" | sha256sum -c --status
mkdir "$d/tree"
tar -xf "$d/payload" --no-same-owner -C "$d/tree"
python3 -I -B "$d/tree/scripts/k3s/bundle.py" verify --bundle "$d/tree/offline" --digest {args.digest} >/dev/null
echo {checksum} > "$d/tree/.ssh-release"
test ! -L /opt/sbi && test ! -e /opt/sbi || exit 1
mv -Tn "$d/tree" /opt/sbi
test ! -d "$d/tree"
"""
        with archive.open('rb') as stream:
            run(script,timeout=3600,stdin=stream)
    finally:
        archive.unlink(missing_ok=True)
    return checksum


def install(args, run, plan, inputs):
    name,hostname=plan["name"],plan["hostname"]
    checksum=stage(args, run, hostname)
    cluster=run(f"""
exec 9>/run/sbi-install.lock
flock -n 9
cd /opt/sbi
test "$(cat .ssh-release)" = {checksum}
mkdir /etc/sbi
mkdir -p /etc/sbi/aliyun/{name}/s3
cd /etc/sbi/aliyun/{name}/s3
python3 -I -B -c 'import json,base64,sys
for k,v in json.load(sys.stdin).items():
 assert k in {json.dumps(list(S3.values())+["ca.crt"])}
 with open(k,"xb") as f: f.write(base64.b64decode(v,validate=True))'
cd /opt/sbi
bash scripts/k3s/bootstrap.sh init --bundle /opt/sbi/offline --digest {args.digest} >/dev/null
k3s kubectl get ns kube-system -o jsonpath='{{.metadata.uid}}'
""",timeout=1200,data=json.dumps(inputs).encode())
    require(re.fullmatch('[a-f0-9-]{36}',cluster),'Invalid cluster receipt')
    command=aliyun_host.script(dict(name=name,mode='single',origin=plan['origin']),{'data-a':hostname},cluster)
    require(run(command,timeout=2400,v3_install=True)=='installed','Unconfirmed V3 installation')
    return cluster


def inspect(run,name,cluster):
    state=json.loads(run(aliyun_ops._command(name,cluster,'inspect'),timeout=120))
    require(state['nodes']==state['readyNodes']==1 and state['database'] is True and
            all(state['services'][role]==[1,1] for role in aliyun_ops.ROLES),'V3 workloads not ready')


class Console:
    def __init__(self,args):
        self.args=args
        self.file=args.state/'projects.json'
        self.rows=json.loads(self.file.read_bytes()) if self.file.exists() else {}
        self.lock=threading.Lock()
        self.busy=False
        self.nonce=secrets.token_bytes(32)
        self.approvals={}
        for row in self.rows.values():
            if row['phase'] in ('installing','checking'):
                row.update(phase='unhealthy' if row.get('cluster') else 'failed',error='Interrupted. Check host state.')
            row.pop('approval',None)
        self.save()

    def save(self):
        with tempfile.NamedTemporaryFile(dir=self.args.state,delete=False) as f:
            f.write(json.dumps(self.rows).encode())
            f.flush()
            os.fsync(f.fileno())
            os.replace(f.name,self.file)

    def ready(self):
        try:
            doc=bundle.manifest(self.args)
            return ('workloads.tar' in doc['files'] and all(p.is_file() and not p.is_symlink()
                    for p in aliyun_boot.sources()) and all((self.args.bundle/f).is_file() for f in doc['files']))
        except (OSError,ValueError,TypeError,KeyError):
            return False

    def status(self):
        with self.lock:
            rows=[{k:v for k,v in r.items() if k not in ('hostname','digest')} for r in self.rows.values()]
            return dict(busy=self.busy,ready=self.ready(),projects=rows)

    def auth(self,row,key,inputs):
        import hmac
        body=json.dumps([row,key,inputs],sort_keys=True,separators=(',',':')).encode()
        return hmac.digest(self.nonce,body,'sha256')

    def ticket(self,req):
        action=req['action']
        require(action in ('plan','apply','inspect','fingerprint'))
        fields={'plan':TARGET|{'privateKey'},'apply':{'name','approval','privateKey'},
                'inspect':{'name','privateKey'},'fingerprint':{'host','port'}}[action]|{'action'}
        require(set(req)==fields or (action in ('plan','apply') and set(req)==fields|{'s3'}))
        if action in ('plan','fingerprint'):
            destination(req['host'],req['port'],self.args.excluded)
            if action=='fingerprint':
                return dict(fingerprint=scan(req['host'],req['port'])[0])
        name,key=req['name'],req['privateKey']
        require(re.fullmatch(NAME,name))
        inputs=None if action=='inspect' else storage(name,req.get('s3'))
        row=self.rows.get(name)
        if action=='plan':
            require(not row or row['phase']=='planned','Project already registered')
            require(all(n==name or p['host']!=req['host'] and p['fingerprint']!=req['fingerprint']
                        or (p['phase']=='planned' and p['expires']<=time.time()) for n,p in self.rows.items()),
                    'SSH host already bound to another project')
            require(re.fullmatch(r'[a-z_][a-z0-9_-]{0,31}',req['user']) and
                    re.fullmatch(FINGERPRINT,req['fingerprint']) and len(req['origin'])<=255 and
                    re.fullmatch('https://[a-zA-Z0-9.-]+',req['origin']))
            require(row or len(self.rows)<100,'Project limit reached')
            row={k:req[k] for k in TARGET}
            with connect(row,key,self.args.socket.parent) as run:
                host=preflight(run)
            aliyun_host._profile(dict(row,mode='single'),{'data-a':host},'preflight')
            row.update(phase='planned',expires=int(time.time())+900,approval=secrets.token_hex(32),
                       digest=self.args.digest,hostname=host)
            self.approvals[name]=self.auth(row,key,inputs)
            self.rows[name]=row
            self.save()
            return
        require(row,'Unknown SSH deployment')
        destination(row['host'],row['port'],self.args.excluded)
        if action=='apply':
            require(self.ready(),'Offline release not available')
            require(row['phase']=='planned' and row['expires']>time.time() and row.get('approval')
                    and secrets.compare_digest(row['approval'],req['approval']) and
                    secrets.compare_digest(self.approvals.get(name,b''),self.auth(row,key,inputs)),
                    'Preview expired or inputs changed. Preview again.')
            row.pop('approval')
            row.pop('expires')
            del self.approvals[name]
            row['phase']='installing'
        else:
            require(row.get('cluster') and row['phase'] in ('installed','unhealthy'),'Not installed')
            row['phase']='checking'
        row.pop('error',None)
        self.save()
        return threading.Thread(target=self.execute,args=(row,key,inputs))

    def execute(self,row,key,inputs):
        cluster=row.get('cluster')
        try:
            with connect(row,key,self.args.socket.parent) as run:
                if not cluster:
                    cluster=install(self.args, run, row, inputs)
                    with self.lock:
                        row.update(cluster=cluster,phase='checking')
                        self.save()
                inspect(run,row['name'],cluster)
            update=dict(phase='installed')
        except aliyun_host.DeploymentFailure as exc:
            update=dict(phase='failed',error=str(exc))
        except Exception:
            update=dict(phase='unhealthy' if cluster else 'failed',
                        error='Health check failed' if cluster else 'Installation not confirmed. Inspect the server before retrying.')
        with self.lock:
            row.update(**update)
            self.busy=False
            self.save()

    def request(self,req):
        if req=={'action':'status'}:
            return self.status()
        with self.lock:
            require(not self.busy,'Another SSH operation is running')
            self.busy=True
        try:
            result=self.ticket(req)
            if isinstance(result,threading.Thread):
                result.start()
            else:
                self.busy=False
                if result:
                    return result
            return self.status()
        except Exception:
            self.busy=False
            raise


class Handler(socketserver.StreamRequestHandler):
    timeout=5
    def handle(self):
        try:
            line=self.rfile.readline(98305)
            require(line.endswith(b'\n') and len(line)<=98304)
            result=self.server.console.request(json.loads(line))
        except Rejected as e:
            result=dict(error=str(e))
        except Exception:
            result=dict(error='Invalid request or SSH preflight failed')
        self.wfile.write(json.dumps(result).encode()+b'\n')


def main():
    p=argparse.ArgumentParser(allow_abbrev=False)
    for key in ('state','socket','bundle'):
        p.add_argument('--'+key,type=Path,required=True)
    p.add_argument('--gid',type=int,required=True)
    p.add_argument('--digest',required=True)
    p.add_argument('--self-ip',action='append',default=[])
    args=p.parse_args()
    os.umask(0o077)
    args.arch='amd64'
    args.excluded=set(str(ipaddress.IPv4Address(i)) for i in args.self_ip if i)
    interfaces=json.loads(subprocess.check_output(['ip','-j','-4','address']))
    args.excluded.update(a['local'] for x in interfaces for a in x.get('addr_info',[]))
    for path in (args.state,args.socket.parent):
        require(path.is_absolute() and path.resolve()==path and path.stat().st_uid==os.geteuid()
                and not path.stat().st_mode & 0o022)
    require(not args.state.stat().st_mode & 0o077)
    with (args.state/'worker.lock').open('a') as lock:
        fcntl.flock(lock,fcntl.LOCK_EX|fcntl.LOCK_NB)
        if args.socket.exists():
            require(stat.S_ISSOCK(args.socket.lstat().st_mode))
            args.socket.unlink()
        with socketserver.UnixStreamServer(str(args.socket),Handler) as server:
            server.console=Console(args)
            os.chown(args.socket,-1,args.gid)
            args.socket.chmod(0o660)
            server.serve_forever()


if __name__=='__main__':
    main()
