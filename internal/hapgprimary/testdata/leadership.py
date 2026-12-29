"""Execute the read-only script with isolated Patroni, SQL and etcd responses."""
import base64
import http.client
import io
import json
from pathlib import Path
import ssl
import sys
from unittest.mock import MagicMock, patch

script = Path("quorum.py").read_text() + Path("leadership.py").read_text()
sys.modules["psycopg2"] = driver = MagicMock()
cur = driver.connect.return_value.cursor.return_value.__enter__.return_value
cfg = {"name": "pg-b", "scope": "test", "postgresql": {"authentication": {"superuser": {"username": "user", "password": "secret"}}}}
sys.argv = ["", "123", "pg-b", "test"]


def exercise(case, recovery=None):
    sys.argv[4:] = [recovery or "strict_sync"] + ([] if recovery is None else ["recovered"])
    probes = []
    calls = []
    def rest(endpoint):
        if endpoint == "/primary":
            probes.append(endpoint)
            changed = case == "demoted" and len(probes) > 1
            return json.dumps({"patroni": {"scope": "test", "name": "pg-a" if case == "wrong-seat" else "pg-b"},
                               "watchdog_failed": case == "watchdog", "scheduled_restart": case == "restart",
                               "state": "running", "role": "replica" if changed or case == "follower" else "primary",
                               "database_system_identifier": "123", "timeline": 3})
        assert endpoint == "/cluster"
        members = [{"role": "leader", "state": "running", "timeline": 3, "name": "pg-b"}]
        if recovery:
            members.extend({"name": name, "role": "replica", "timeline": 2 if case == "old" else 3,
                            "state": "streaming", "tags": {"nofailover": case != "unlocked"}}
                           for name in ("pg-a", "pg-c"))
            if case == "missing":
                members.pop()
        return json.dumps({"scope": "test", "members": members,
                           "scheduled_switchover": case == "switch"})

    def request(method, endpoint, payload, headers):
        assert method == "POST" and endpoint == "/v3/kv/txn"

        def encode(value):
            return base64.b64encode(value.encode()).decode()

        keys = [encode("/service/test/" + k) for k in ("leader", "members/pg-b", "initialize", "config", "maintenance", "failover")]
        assert json.loads(payload) == {"success": [{"request_range": {"key": k, "serializable": False}} for k in keys]}
        calls.append(keys)
        second = len(calls) > 1
        if case == "quorum" or case == "lost" and second:
            raise OSError("unavailable")
        leader = {"create_revision": "33", "lease": "10" if case == "replaced" and second else "9",
                  "value": encode("pg-c" if case == "other" else "pg-b")}
        member = {"create_revision": "34" if case == "rejoined" and second else "25",
                  "lease": "11" if case == "foreign-lease" or case == "new-lease" and second else "9",
                  "value": encode(json.dumps(dict(role="replica" if case == "stale" else "primary", state="running",
                                                   timeline=2 if case == "stale-tli" else 3, xlog_location=len(calls))))}
        init = {"value": encode("234" if case == "foreign" else "123"), "mod_revision": "10"}
        cfg = dict(pause=case == "pause", synchronous_mode=True,
                   synchronous_mode_strict=case != "downgrade", synchronous_node_count=1)
        config = {"mod_revision": "39" if case == "changed" and second else "19", "value": encode(json.dumps(cfg))}
        rows = (leader, member, init, config, {} if case == "maintenance" and second else None,
                {} if case == "failover" else None)
        responses = []
        for k, row in zip(keys, rows):
            page = {} if row is None else {"count": "1", "kvs": [dict(row, key=k)]}
            responses.append({"response_range": page})
        response.status = 200
        response.read.return_value = json.dumps({"header": {"cluster_id": "8"}, "responses": responses, "succeeded": True})

    cur.fetchone.return_value = ("123", False, "off", case != "tls", "00000002" if case == "timeline" else "00000003")
    if recovery:
        cur.fetchone.side_effect = [cur.fetchone.return_value, ("0/AE",)]
        cur.fetchall.return_value = [("pg-a", "async" if case == "async" else "sync", True, True),
                                     ("pg-a" if case == "duplicate" else "pg-c", "async", case != "plain", case != "lag")]
    with patch("builtins.open", return_value=io.StringIO(json.dumps(cfg))), patch("ssl.create_default_context"), \
         patch("http.client.HTTPSConnection") as conn, patch("sys.stdout", new_callable=io.StringIO) as out:
        response = conn.return_value.getresponse.return_value
        conn.return_value.request.side_effect = request
        try:
            exec(script, dict(rest=rest, sys=sys, json=json, http=http, ssl=ssl, base64=base64))
        except SystemExit as err:
            assert err.code == 1 and not out.getvalue()
            return False
        assert len(calls) == len(probes) == 2
        assert json.loads(out.getvalue()) == dict(cluster=8, revision=33, lease=9, timeline=3)
        return True


assert exercise("ok")
for case in ("quorum", "lost", "replaced", "other", "timeline", "tls", "switch", "follower",
             "demoted", "wrong-seat", "watchdog", "restart", "rejoined", "new-lease", "foreign-lease", "stale", "stale-tli",
             "foreign", "pause", "downgrade", "changed", "maintenance", "failover"):
    assert not exercise(case), case

assert exercise("ok", "strict_sync")
assert exercise("async", "async")
for case in ("async", "old", "unlocked", "missing", "duplicate", "plain", "lag", "lost", "replaced"):
    assert not exercise(case, "strict_sync"), case
