import io
import json
import os
from pathlib import Path
import sys
from unittest.mock import MagicMock, patch

script = Path("failover_replica.py").read_text()
sys.modules["psycopg2"] = pg = MagicMock()
sys.modules["psycopg2.extensions"] = ext = MagicMock()
ext.parse_dsn.side_effect = lambda dsn: dict(host=dsn, sslmode="verify-full", port="5432")
cfg = dict(name="pg-b", scope="test", postgresql=dict(authentication=dict(superuser=dict(username="root",password="secret"))))
cur = pg.connect.return_value.cursor.return_value.__enter__.return_value


def exercise(case, mode="sample"):
    sys.argv = ["", "123", "pg-b", "test", "pg-a", "7", "9", "100", "18", mode]
    def require(x):
        if not x:
            sys.exit(1)
    calls = []
    def quorum(scope, source):
        calls.append((scope, source))
        return (9, 100, 19 if case == "lease" and len(calls) > 1 else 18)
    probes = []
    def rest(path):
        probes.append(path)
        assert path == "/patroni"
        return json.dumps(dict(role="master" if case=="promoted" else "replica",state="running",
                               patroni=dict(scope="wrong" if case=="scope" else "test",
                                            name="pg-c" if case=="seat" and len(probes)>1 else "pg-b"),
                               database_system_identifier="123", timeline=7, pause=case=="pause",
                               tags=dict(nofailover=case=="blocked",nosync=case=="nosync")))
    receiver = (None,)*5 if case=="disconnect" else ("streaming", 7, "pg-a", 5432, "pg-a")
    cur.fetchone.side_effect = [("123", True, "on", case!="tls", "not paused", 8 if case=="timeline" else 7,
                                 "4321", 132, "pg-c" if case=="wrong" else "pg-a", *receiver),("/tmp",)]
    with patch("builtins.open", return_value=io.StringIO(json.dumps(cfg))),patch("sys.stdout",new_callable=io.StringIO) as out:
        try:
            exec(script,dict(require=require,sys=sys,quorum=quorum,rest=rest,psycopg2=pg,json=json,REPLICA_QUERY="query"))
        except SystemExit:
            return None
        assert len(calls)==(2 if mode=="pin" else 0)
        assert "secret" not in out.getvalue()
        return json.loads(out.getvalue())

assert exercise("ok","pin")["replay"]==4321
assert exercise("disconnect","pin") is None
assert exercise("lease","pin") is None
assert exercise("disconnect")["eligible"]
assert not exercise("blocked")["eligible"]
assert not exercise("nosync")["sync_allowed"]
for bad in ("tls","pause","promoted","timeline","wrong","scope","seat"):
    assert exercise(bad) is None,bad
