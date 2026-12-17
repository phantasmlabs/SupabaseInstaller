"""Register opt-in local services without publishing anything by default."""
import json,os
from pathlib import Path
os.umask(0o077)
p=Path('compose.yml')
cfg=json.loads(p.read_text())
services=cfg['services']
services.setdefault('direct-db',dict(image='haproxy:3.0',networks=['apps','front'],
    profiles=['optional'],ports=['127.0.0.1:18433:5432'],restart='unless-stopped',
    volumes=['./direct-db.cfg:/usr/local/etc/haproxy/haproxy.cfg:ro']))
services.setdefault('imgproxy',dict(image='darthsim/imgproxy:v3.30.1',networks=['apps'],
    profiles=['optional'],restart='unless-stopped',volumes=['objects:/var/lib/storage:ro'],
    environment=dict(IMGPROXY_BIND=':5001',IMGPROXY_LOCAL_FILESYSTEM_ROOT='/',
        IMGPROXY_ALLOWED_SOURCES='local:///var/lib/storage/',IMGPROXY_MAX_SRC_RESOLUTION='16.8',
        IMGPROXY_USE_ETAG='true',IMGPROXY_AUTO_WEBP='true')))
Path('api-tls').mkdir(mode=0o700,exist_ok=True)
services.setdefault('api-tls',dict(image='nginx:alpine',networks=['apps','front'],profiles=['optional'],
    ports=['127.0.0.1:18443:8443'],restart='unless-stopped',
    volumes=['./api-tls.conf:/etc/nginx/nginx.conf:ro','./api-tls:/etc/nginx/ssl:ro']))
Path('upstream.cfg').write_text(Path('gateway.cfg').read_text().replace('bind :8088','bind 127.0.0.1:18087'))
for i in range(1,4):
    services.setdefault(f'upstream-{i}',dict(image='haproxy:3.0',network_mode=f'service:worker-{i}',
        restart='unless-stopped',profiles=['burst'] if i==3 else [],
        volumes=['./upstream.cfg:/usr/local/etc/haproxy/haproxy.cfg:ro']))
tmp=p.with_suffix('.optional')
tmp.write_text(json.dumps(cfg,indent=2))
tmp.replace(p)
