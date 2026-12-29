"""Root-owned, operation-scoped HTTPS inputs. Never overwrite another project's files."""
import ipaddress
import json
import os
from pathlib import Path
import re
import tempfile
from urllib.parse import urlsplit

import standard_gateway as gateway
from ssh_deploy import require

ENTRIES = Path('/etc/sbi/manager/entries')


def path(operation):
    require(re.fullmatch('[a-f0-9]{32}', operation))
    return ENTRIES / (operation + '.json')


def validate(config):
    require(isinstance(config, dict) and set(config) <=
            {'api', 'entryVIP', 'entryHaVip', 'cachePublicTable', 'tlsDirectory'})
    url = urlsplit(config['api'])
    require(url.scheme == 'https' and url.hostname and gateway.dns(url.hostname)
            and url.netloc in (url.hostname, url.hostname + ':443')
            and url.path in ('', '/') and not url.query and not url.fragment)
    require(not ('entryVIP' in config and 'entryHaVip' in config))
    for field in ('entryVIP', 'entryHaVip'):
        if field in config:
            ip = ipaddress.IPv4Address(config[field])
            require(str(ip) == config[field] and ip.is_private and not
                    (ip.is_loopback or ip.is_link_local or ip.is_unspecified or ip.is_reserved))
    if 'tlsDirectory' in config:
        require(isinstance(config['tlsDirectory'],str) and Path(config['tlsDirectory']).is_absolute())
    if 'cachePublicTable' in config:
        import standard_cache
        standard_cache.validate(config['cachePublicTable'])
    return url.hostname


def preflight(config, current=None):
    host = validate(config)
    if 'tlsDirectory' in config:
        source = Path(config['tlsDirectory'])
    elif current and (gateway.TLS_ROOT / current['operation']).exists():
        source = gateway.TLS_ROOT / current['operation']
    else:
        source = Path('/etc/letsencrypt/live') / host
    gateway.verify_tls(host, *gateway.read_certificate(source))


def publish(dest, data):
    dest.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
    require(not dest.parent.is_symlink() and dest.parent.stat().st_uid == os.geteuid()
            and not dest.parent.stat().st_mode & 0o022)
    with tempfile.NamedTemporaryFile(dir=dest.parent) as f:
        f.write(data)
        f.flush()
        os.fsync(f.fileno())
        try:
            os.link(f.name, dest)
        except FileExistsError:
            require(not dest.is_symlink() and dest.is_file() and dest.stat().st_uid == os.geteuid()
                    and not dest.stat().st_mode & 0o077 and dest.read_bytes() == data,
                    'Existing HTTPS inputs differ. Review the project binding before retrying.')


def install(source, record):
    require(record['installed'])
    config = json.loads(Path(source).read_bytes())
    host = validate(config)
    op = record['operation']
    target = path(op)
    directory = config.pop('tlsDirectory', None)
    if directory is not None:
        root = Path(directory)
        require(root.is_absolute())
        chain, key = gateway.read_certificate(root)
        gateway.verify_tls(host, chain, key)
        publish(gateway.TLS_ROOT / op / 'fullchain.pem', chain)
        publish(gateway.TLS_ROOT / op / 'privkey.pem', key)
    gateway.verify_tls(host, *gateway.certificate(host, op))
    config.update(name=record['name'], namespace=record['namespace'], operation=op)
    publish(target, json.dumps(config, sort_keys=True).encode())
