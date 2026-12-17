"""Install Studio for the local Docker lab. Run in the live lab directory."""
import json,os,secrets
from pathlib import Path
os.umask(0o077)
path=Path('compose.yml')
cfg=json.loads(path.read_text())
binding=json.loads(Path('binding.json').read_text())
services=cfg['services']
cfg['networks']['studio']={'internal':True}
key=services.get('meta',{}).get('environment',{}).get('CRYPTO_KEY') or secrets.token_hex(32)
db=services['node-a']['environment']['PATRONI_SUPERUSER_PASSWORD']
storage=services['storage-1']['environment']
def service(image,env):
    return dict(image=image,environment=env,networks=['studio'],restart='unless-stopped')
services['meta']=service('supabase/postgres-meta:v0.100.1',dict(PG_META_PORT='8080',PG_META_DB_HOST='studio-entry',PG_META_DB_PORT='15432',PG_META_DB_NAME='postgres',PG_META_DB_USER='postgres',PG_META_DB_PASSWORD=db,CRYPTO_KEY=key))
services['studio']=service('supabase/studio:2026.11.30-sha-2135b29',dict(
    HOSTNAME='0.0.0.0',DEFAULT_ORGANIZATION_NAME='Supabase Manager',DEFAULT_PROJECT_NAME=binding['name'],
    STUDIO_PG_META_URL='http://meta:8080',PG_META_CRYPTO_KEY=key,POSTGRES_HOST='studio-entry',
    POSTGRES_USER_READ_WRITE='postgres',POSTGRES_DB='postgres',POSTGRES_PORT='15432',POSTGRES_PASSWORD=db,
    SUPABASE_URL='http://studio-entry:18000',SUPABASE_PUBLIC_URL='http://127.0.0.1:18089',
    AUTH_JWT_SECRET=storage['AUTH_JWT_SECRET'],SUPABASE_ANON_KEY=storage['ANON_KEY'],SUPABASE_SERVICE_KEY=storage['SERVICE_KEY'],
    ENABLED_FEATURES_LOGS_ALL='false',PGRST_DB_SCHEMAS='public,storage,graphql_public',PGRST_DB_EXTRA_SEARCH_PATH='public',PGRST_DB_MAX_ROWS='1000'))
services['studio-entry']=dict(image='nginx:alpine',networks=['front','apps','studio'],ports=['127.0.0.1:18092:8080'],restart='unless-stopped',volumes=['./studio.conf:/etc/nginx/nginx.conf:ro'])
tmp=path.with_suffix('.studio')
tmp.write_text(json.dumps(cfg,indent=2))
tmp.replace(path)
binding['studioPort']=18092
tmp=Path('binding.studio')
tmp.write_text(json.dumps(binding))
tmp.chmod(0o444)
tmp.replace('binding.json')
