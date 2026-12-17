"""Mount just the local project's four legacy credentials in the manager."""
import json,os
from pathlib import Path
os.umask(0o077)
binding=json.loads(Path('binding.json').read_text())
env=dict(line.split('=',1) for line in Path('.env').read_text().splitlines() if '=' in line)
data={'id':'ha.k3s-'+binding['operation'],'cluster':binding['cluster'],'values':{name:env[var] for name,var in
    [('serviceRoleKey','SERVICE'),('anonKey','ANON'),('jwtSecret','JWT_SECRET'),('databasePassword','DBPASS')]}}
path=Path('runtime-keys.json')
tmp=path.with_suffix('.next')
tmp.write_text(json.dumps(data))
tmp.chmod(0o444)
tmp.replace(path)
overlay=Path('manager.yml')
text=overlay.read_text()
if '/run/runtime-keys.json' not in text:
    overlay.write_text(text.replace('    volumes:\n','    volumes:\n      - '+str(path.resolve())+':/run/runtime-keys.json:ro\n',1))
