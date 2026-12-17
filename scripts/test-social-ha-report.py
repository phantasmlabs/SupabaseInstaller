"""Execute the production reader with PostgreSQL TLS and a disposable Patroni health stub."""
from pathlib import Path
import argparse
import secrets
import subprocess
import sys
import tempfile

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "scripts/ha-lab"))
from fixture import Docker, dependencies, inputs

TEST = r'''
import http.server
import json
import ssl
import subprocess
import sys
import threading
from pathlib import Path

class Health(http.server.BaseHTTPRequestHandler):
    primary = True
    def log_message(self, *args):
        pass
    def do_GET(self):
        self.send_response(200 if self.path == "/primary" and Health.primary else 503)
        self.end_headers()
        self.wfile.write(b'{"role":"primary","state":"running"}')

srv = http.server.HTTPServer(("127.0.0.1",8008),Health)
tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
tls.load_cert_chain("/tmp/lab/server.crt","/tmp/lab/server.key")
srv.socket = tls.wrap_socket(srv.socket,server_side=True)
threading.Thread(target=srv.serve_forever,daemon=True).start()
psql = ["psql","-XqAtw","-v","ON_ERROR_STOP=1","-h","/tmp","-U","supabase_admin","postgres"]
system = subprocess.check_output(psql+["-c","select system_identifier from pg_control_system()"],text=True).strip()
sql = Path("/tmp/query.sql").read_text().strip().removesuffix(";")
def read(system_id,host="pg-a",query=sql):
    return subprocess.run(["python3","-I","-B","/tmp/reader.py",system_id,host,query],capture_output=True)
def check(ok):
    if not ok:
        raise RuntimeError("incorrect report or read-only boundary")

subprocess.run(psql,input=b"""
CREATE SCHEMA auth;
CREATE TABLE auth.audit_log_entries(created_at timestamptz,payload jsonb);
INSERT INTO auth.audit_log_entries VALUES
(now(),'{"action":"login","actor_id":"private","traits":{"provider":"custom:wechat"}}'),
(now(),'{"action":"login","actor_id":"private","traits":{"provider":"custom:wechat"}}'),
(now(),'{"action":"identity_unlinked","traits":{"provider":"custom:taobao"}}'),
(now(),'{"action":"login","traits":{"provider":"email"}}'),
(now()-interval '40 days','{"action":"login","traits":{"provider":"custom:wechat"}}');
""",check=True)
res = read(system)
if res.returncode:
    print(res.stderr.decode().splitlines()[-1][:140])
    sys.exit(1)
rows = json.loads(res.stdout)
check(len(rows)==2 and b'private' not in res.stdout)
by_name = {row['provider']:row for row in rows}
check(by_name['custom:wechat']['logins']==2 and by_name['custom:wechat']['unique_users']==1)
check(by_name['custom:taobao']['recorded_unlinks']==1)
check(read("123").returncode!=0 and read(system,"pg-b").returncode!=0)
Health.primary=False
check(read(system).returncode!=0)
srv.shutdown()
'''


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("cache",type=Path)
    files,_ = inputs(dependencies(parser.parse_args().cache))
    src = ROOT/"internal/hapgprimary"
    files["tmp/reader.py"] = (src/"rest.py").read_bytes()+b"\n"+(src/"social_report.py").read_bytes()
    files["tmp/check.py"] = TEST.encode()
    files["tmp/query.sql"] = (ROOT/"internal/contracts/social-audit.sql").read_bytes()
    with tempfile.TemporaryDirectory() as tmp:
        subprocess.run(["openssl","req","-x509","-newkey","rsa:2048","-nodes","-days","1",
                        "-subj","/CN=pg-a","-addext","subjectAltName=DNS:pg-a",
                        "-keyout","server.key","-out","server.crt"],cwd=tmp,check=True,stderr=subprocess.DEVNULL)
        for name in ("server.crt","server.key"):
            files["tmp/"+name]=(Path(tmp)/name).read_bytes()
    lab=Docker("sbi-ha-"+secrets.token_hex(16))
    lab.verify()
    try:
        ident=lab.create("report",r"""
apk add --quiet --no-network --no-scripts /tmp/ha/*.apk
su-exec postgres initdb -D /tmp/lab --auth=trust --no-locale -U supabase_admin >/dev/null
mkdir -p /run/supabase-ha/tls
cp /tmp/server.crt /run/supabase-ha/tls/pg-ca.crt
cp /tmp/server.* /tmp/lab/
chmod 600 /tmp/lab/server.key
chown postgres:postgres /tmp/lab/server.*
echo '{"postgresql":{"authentication":{"superuser":{"username":"supabase_admin","password":"fixture"}}}}' >/run/supabase-ha/patroni.json
su-exec postgres pg_ctl -D /tmp/lab -o "-k /tmp -c listen_addresses=127.0.0.1 -c ssl=on" -l /tmp/lab.log -w start
python3 -I -B /tmp/check.py
su-exec postgres pg_ctl -D /tmp/lab -m fast -w stop
""",files,offline=True)
        if lab.command("wait",ident,timeout=60)!="0":
            raise SystemExit(lab.command("logs",ident)[-650:] or "report failed")
        print("HA TLS report, aggregation, identity and role checks passed")
    finally:
        lab.cleanup()


if __name__=="__main__":
    main()
