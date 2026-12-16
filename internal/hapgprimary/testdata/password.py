import base64
import hashlib
import hmac
import json
from pathlib import Path
import sys
import tempfile
from unittest.mock import MagicMock, patch

driver = MagicMock()
sys.modules["psycopg2"] = driver
sys.modules["psycopg2.extras"] = driver.extras
code = {}
source = "\n".join(Path(name).read_text() for name in ("rest.py","quorum.py","upgrade_apps.py","password.py"))
exec(source.removesuffix("\nrotate_member()\n"), code)
old = code["role_secrets"]("a"*43, "0"*64)
new = code["role_secrets"]("b"*43, "0"*64)
assert len(new)==8 and len(set(new.values()))==3
assert old["ha_repl"] != new["ha_repl"] and old["ha_pool_meta"] != new["ha_pool_meta"]


def verifier(password):
    key = hashlib.pbkdf2_hmac("sha256", password.encode(), b"abc", 4096)
    a = hashlib.sha256(hmac.digest(key,b"Client Key","sha256")).digest()
    b = hmac.digest(key,b"Server Key","sha256")
    return "SCRAM-SHA-256$4096:YWJj$"+base64.b64encode(a).decode()+":"+base64.b64encode(b).decode()


cur = MagicMock()
for roles,expected in ((old,False),(new,True)):
    cur.fetchall.return_value=[(k,verifier(v)) for k,v in roles.items()]
    assert code["credential_state"](cur,old,new) is expected
cur.fetchall.return_value[0]=("supabase_admin",verifier("a"*43))
try:
    code["credential_state"](cur,old,new)
    raise AssertionError("mixed credentials accepted")
except SystemExit:
    pass

with tempfile.TemporaryDirectory() as d, patch("os.kill") as hup:
    path = Path(d)/"patroni.json"
    pgpass=path.with_name("pgpass")
    pgpass.write_text("pg-a:5432:*:ha_repl:"+old["ha_repl"]+"\n")
    auth={"superuser":{},"replication":{}}
    cfg={"restapi":{"authentication":{}},"postgresql":{"pgpass":str(pgpass),"authentication":auth}}
    code["reload_member"](path,cfg,old,new)
    state=json.loads(path.read_bytes())
    assert state["postgresql"]["authentication"]["replication"]["password"]==new["ha_repl"]
    assert state["restapi"]["authentication"]["password"]==new["supabase_admin"]
    assert old["ha_repl"] not in pgpass.read_text() and new["ha_repl"] in pgpass.read_text()
    assert path.stat().st_mode&0o777==0o600
    hup.assert_called_once()
