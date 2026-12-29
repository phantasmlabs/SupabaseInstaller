"""Bind a fixed Nginx inclusion point to one V3 installation."""
import json
import os
from pathlib import Path
import re
import subprocess
import tempfile
from urllib.parse import urlsplit

BINDING = Path('/etc/sbi/manager/binding')
ROOT = Path('/etc/sbi/auth-keys')
SITE = Path('/etc/nginx/sites-enabled/supabase_config')
MARK = ' set $sbi_auth $http_authorization;\n if ($sbi_auth = "") { set $sbi_auth "Bearer $sbi_key"; }\n'
HEADER = '  proxy_set_header Authorization $sbi_auth;\n'


def require(ok):
    if not ok:
        raise ValueError('unverified V3 API gateway')


def include_path(b):
    require(re.fullmatch('[a-f0-9]{32}', b['operation']))
    return ROOT/(b['operation']+'.conf')


def render(site,b):
    host=urlsplit(b['api']).hostname
    require(host and site.count(' server_name '+host+';')==2 and site.count(' listen 443 ssl;')==1)
    include=' include '+str(include_path(b))+';\n'
    require(site.count(MARK)==1 and site.count(HEADER)==5 and site.count(' set $sbi_valid 0;')==1)
    if include in site:
        require(site.count(include)==1 and MARK+include in site and site.count(HEADER+'  proxy_set_header apikey $sbi_forward_key;\n')==5)
        return site
    require('sbi_forward_key' not in site and '/etc/sbi/auth-keys/' not in site)
    return site.replace(MARK,MARK+include).replace(HEADER,HEADER+'  proxy_set_header apikey $sbi_forward_key;\n')


def rules(bundle):
    lines=['set $sbi_forward_key $http_apikey;']
    if bundle:
        for kind,field,prefix in [('supabasePublishableKey','anonKeyAsymmetric','sb_publishable_'),
                                  ('supabaseSecretKey','serviceRoleKeyAsymmetric','sb_secret_')]:
            key,token=bundle[kind],bundle[field]
            require(re.fullmatch(prefix+r'[a-zA-Z0-9_-]{22}_[a-zA-Z0-9_-]{8}',key))
            require(re.fullmatch(r'[a-zA-Z0-9_-]+\.[a-zA-Z0-9_-]+\.[a-zA-Z0-9_-]{86}',token) and len(token)<1024)
            # A separate user bearer token always takes precedence.
            lines.append(f'if ($sbi_key = "{key}") {{ set $sbi_valid 1; set $sbi_forward_key "{token}"; }}')
            lines.append(f'if ($sbi_auth = "Bearer {key}") {{ set $sbi_auth "Bearer {token}"; }}')
    return ('\n'.join(lines)+'\n').encode()


def atomic(path, data):
    with tempfile.NamedTemporaryFile(dir=path.parent,delete=False) as f:
        try:
            f.write(data)
            f.flush()
            os.fsync(f.fileno())
            os.replace(f.name,path)
        finally:
            Path(f.name).unlink(missing_ok=True)


def reload_site():
    for cmd in [['/usr/sbin/nginx','-t'],['/usr/bin/systemctl','reload','nginx']]:
        subprocess.run(cmd,check=True,timeout=20,stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL)


def update(path, before, after):
    if before==after:
        return
    require(path.read_bytes()==before)
    atomic(path,after)
    try:
        reload_site()
    except Exception:
        atomic(path,before)
        reload_site()
        raise


def check(path):
    require(path.resolve()==path and path.is_file() and path.stat().st_uid==0 and not path.stat().st_mode & 0o077)


def install():
    b=json.loads(BINDING.read_text())
    check(SITE)
    before=SITE.read_bytes()
    after=render(before.decode(),b).encode()
    path=include_path(b)
    if not path.exists():
        require(before!=after)
        atomic(path,rules(None))
    check(path)
    if before!=after:
        require(path.read_bytes()==rules(None))
    update(SITE,before,after)


def apply(binding,bundle):
    b=json.loads(BINDING.read_text())
    require(binding==dict(project='ha.k3s-'+b['operation'],cluster=b['cluster'],
                          namespace=b['namespace'],application=b['name']))
    check(SITE)
    site=SITE.read_text()
    require(render(site,b)==site)
    path=include_path(b)
    check(path)
    update(path,path.read_bytes(),rules(bundle))
