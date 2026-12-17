import json
from pathlib import Path
p=Path('gateway.cfg')
text=p.read_text()
if 'backend realtime' not in text:
    text=text.replace('  default_backend missing','  use_backend realtime if { path /realtime/v1/websocket }\n  default_backend missing')
    text+="""
backend realtime
  mode http
  http-request set-header Host realtime-dev.supabase-realtime
  http-request set-path /socket/websocket
  timeout tunnel 1h
  server rt-1 rt-1:4000 check
  server rt-2 rt-2:4000 check
"""
    p.write_text(text)
prefix=text[:text.index('frontend api')]
for port in [5432,6543]:
    prefix+=f'listen sql-{port}\n  mode tcp\n  bind :{port}\n'
    for i in [1,2]:
        prefix+=f'  server pool-{i} pool-{i}:{port} check\n'
Path('pool.cfg').write_text(prefix)
cfg=Path('compose.yml')
data=json.loads(cfg.read_text())
data['services']['pool-front']=dict(image='haproxy:3.0',networks=['apps','front'],restart='unless-stopped',volumes=['./pool.cfg:/usr/local/etc/haproxy/haproxy.cfg:ro'],ports=['127.0.0.1:18432:5432','127.0.0.1:18543:6543'])
cfg.write_text(json.dumps(data,indent=2))
