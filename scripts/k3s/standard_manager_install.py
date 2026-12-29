"""First-host Manager with a private, immutable V3 binding and no kubeconfig."""
import base64
import http.client
import json
import os
from pathlib import Path
import re
import secrets
import socket
import subprocess
import time

from bundle import require
import standard_binding
import standard_gateway

ROOT = Path('/etc/sbi-standard-manager')
STATE = Path('/var/lib/sbi-standard-manager')
CONTROL = '/run/sbi-project-join/control.sock'
BINARY = Path('/opt/sbi/bin/manager')
UNIT = 'sbi-standard-manager.service'
SYSTEM = Path('/etc/systemd/system') / UNIT
TEMPLATE = Path(__file__).resolve().parents[2] / 'deploy' / UNIT
CREDENTIALS = Path('/run/credentials') / UNIT
ORIGIN = r'https://(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}'


def add_arguments(parser):
    parser.add_argument('--manager-binary', type=Path)
    parser.add_argument('--manager-port', type=int, default=18080)


def _api(args):
    if args.entry_config:
        return json.loads(args.entry_config.read_bytes())['api'].removesuffix('/').removesuffix(':443')
    return args.project_origin


def _validate(record, api, port):
    require(1024 <= port < 65536, 'invalid Manager port')
    for origin in (record['identity']['origin'], api):
        require(re.fullmatch(ORIGIN, origin) and len(origin) <= 261,
                'Manager requires plain HTTPS domain origins without custom ports')


def prepare(call, record, root, state, control, port=18080, api=None, *, credentials=None):
    """Prepare a binding from installation-owned immutable keys and Services only."""
    root, state = Path(root).absolute(), Path(state).absolute()
    credentials = credentials or root
    site = record['identity']['origin']
    api = api or site
    _validate(record, api, port)
    require(record.get('installed') and Path(control).is_absolute(), 'expected installed project and local socket')
    addresses = standard_gateway.upstreams(call, record)
    _, token = standard_gateway.legacy_keys(call, record)
    binding = dict(name=record['name'], namespace=record['namespace'], operation=record['operation'],
                   cluster=record['identity']['cluster'], site=site, api=api,
                   authIP=addresses['auth'].split(':')[0], storageIP=addresses['storage'].split(':')[0],
                   tokenFile=str(credentials/'token'))
    root.mkdir(mode=0o700, parents=True, exist_ok=True)
    require(not root.is_symlink() and root.stat().st_uid == os.geteuid() and not root.stat().st_mode & 0o077,
            'private Manager configuration directory required')
    standard_binding.publish(root/'binding', json.dumps(binding,sort_keys=True).encode())
    standard_binding.publish(root/'token', token.encode())
    for key in ('master','provisioner'):
        file = root/key
        if not file.exists():
            require(not (state/'manager.db').exists(), 'missing key for existing Manager')
            value = base64.b64encode(secrets.token_bytes(32)) if key=='master' else secrets.token_hex(32).encode()
            standard_binding.publish(file,value)
        require(not file.is_symlink() and file.is_file() and not file.stat().st_mode & 0o077
                and file.stat().st_uid == os.geteuid() and re.fullmatch(rb'[A-Za-z0-9+/=]{44,64}',file.read_bytes()),
                'invalid Manager key file')
    listen = f'127.0.0.1:{port}'
    return dict(MANAGER_LISTEN_ADDR=listen, PUBLIC_ORIGIN='http://'+listen,
                MANAGER_MODE='cluster', MANAGER_PROJECT_ONLY='1',
                MANAGER_DATABASE_PATH=str(state/'manager.db'),
                FUNCTION_UPLOAD_SPOOL_DIR=str(state/'function-uploads'),
                CLUSTER_PROJECT_BINDING_FILE=str(credentials/'binding'),
                PROJECT_SERVERS_SOCKET=str(control), PROVISIONER_URL='http://127.0.0.1:0',
                MASTER_ENCRYPTION_KEY=(root/'master').read_text(),
                PROVISIONER_TOKEN=(root/'provisioner').read_text())


def system(*commands, check=True):
    return subprocess.run(['systemctl',*commands],check=check,stdout=subprocess.DEVNULL,
                          stderr=subprocess.DEVNULL,timeout=50).returncode == 0


def preflight(args):
    if not getattr(args,'manager_binary',None):
        return
    _validate({'identity':{'origin':args.project_origin}}, _api(args), args.manager_port)
    require(args.manager_binary == BINARY and BINARY.resolve() == BINARY and BINARY.is_file()
            and os.access(BINARY,os.X_OK) and all(not f.stat().st_uid and not f.stat().st_mode & 0o022
                                                 for f in (BINARY, *BINARY.parents)),
            'expected a trusted /opt/sbi/bin/manager')
    require(not ROOT.is_symlink() and not SYSTEM.is_symlink(), 'unsafe Manager target')
    if ROOT.exists():
        require(not ROOT.stat().st_uid and not ROOT.stat().st_mode & 0o077,
                'insecure Manager configuration')
        b = json.loads((ROOT/'binding').read_bytes())
        require((b['name'],b['namespace'],b['api'],b['site'])==
                (args.project,args.namespace,_api(args),args.project_origin),
                'Manager already bound to a different project')
    else:
        require(not SYSTEM.exists() and not STATE.exists() and not STATE.is_symlink()
                and not Path('/var/lib/private/sbi-standard-manager').exists(),
                'refusing to adopt existing Manager state')
    if SYSTEM.exists():
        require(SYSTEM.read_bytes()==TEMPLATE.read_bytes() and not SYSTEM.stat().st_uid
                and not SYSTEM.stat().st_mode & 0o022, 'different Manager unit exists')
        if system('is-active','--quiet',UNIT,check=False):
            return
    with socket.socket() as sock:
        try:
            sock.bind(('127.0.0.1',args.manager_port))
        except OSError as exc:
            raise ValueError('Manager port occupied. Preserve the existing server and select --manager-port.') from exc


def healthy(port):
    conn = http.client.HTTPConnection('127.0.0.1',port, timeout=28)
    try:
        conn.request('GET','/health/ready')
        return conn.getresponse().status == 204
    except (OSError,http.client.HTTPException):
        return False
    finally:
        conn.close()


def install(args, record, call):
    if not getattr(args,'manager_binary',None):
        return None
    preflight(args)
    existing = SYSTEM.exists()
    active = existing and system('is-active','--quiet',UNIT,check=False)
    enabled = existing and system('is-enabled','--quiet',UNIT,check=False)
    env = prepare(call,record,ROOT,STATE,CONTROL,args.manager_port,_api(args),credentials=CREDENTIALS)
    # Only new installations get the enrollment requirement by default.
    # Preserve a previous file byte-for-byte, including an explicit policy.
    path=ROOT/'manager.env'
    data=''.join(f'{k}={v}\n' for k,v in env.items()).encode()
    if path.exists():
        require(not path.is_symlink() and path.is_file() and path.stat().st_uid==os.geteuid() and
                not path.stat().st_mode & 0o077,'invalid Manager environment file')
        previous=path.read_bytes()
        if previous in (data+b'SBI_REQUIRE_ADMIN_MFA=1\n',data+b'SBI_REQUIRE_ADMIN_MFA=0\n'):
            data=previous
    elif not existing and not (STATE/'manager.db').exists():
        data+=b'SBI_REQUIRE_ADMIN_MFA=1\n'
    standard_binding.publish(path,data)
    if not existing:
        standard_binding.publish(SYSTEM,TEMPLATE.read_bytes())
        SYSTEM.chmod(0o644)
    try:
        system('daemon-reload')
        if not active:
            system('start',UNIT)
        deadline = time.monotonic()+90
        while not healthy(args.manager_port):
            require(time.monotonic()<deadline, 'Manager did not confirm its project socket')
            time.sleep(2)
        if not enabled:
            system('enable',UNIT)
    except BaseException:
        # Never reset a database or destroy its encryption key on a failed start.
        # A replay must use the same identity and credentials.
        if not active:
            system('stop',UNIT)
        if not enabled:
            system('disable',UNIT)
        if not existing and SYSTEM.read_bytes()==TEMPLATE.read_bytes():
            SYSTEM.unlink()
            system('daemon-reload')
        raise
    return dict(origin=env['PUBLIC_ORIGIN'], projectID='ha.k3s-'+record['operation'], service=UNIT)
