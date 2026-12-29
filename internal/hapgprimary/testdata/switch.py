"""Run the actual action script with deterministic SQL/Patroni responses."""
import hashlib
import json
from pathlib import Path
import sys
from tempfile import TemporaryDirectory
from unittest.mock import MagicMock, patch

script = Path("switch.py").read_text()
sys.modules["psycopg2"] = driver = MagicMock()
cur = driver.connect.return_value.cursor.return_value.__enter__.return_value
admin = {"username": "user", "password": "test"}
system = "1111222233334444555"
key = b"f" * 64
checksum = hashlib.sha256(key).hexdigest()


def exercise(case, mode="strict_sync"):
    with TemporaryDirectory() as tmp:
        directory = Path(tmp)
        path = directory / "patroni.json"
        cfg = {"name": "pg-a", "scope": "test", "restapi": {"authentication": admin},
               "postgresql": {"authentication": {"superuser": admin}}}
        path.write_text(json.dumps(cfg))
        (directory / "pgsodium_root.key").write_bytes(key)
        (directory / ".ha-seed").write_text(f"seed {system} {checksum} /seed-config/pgsodium_root.key")
        leader = {"name": "pg-a", "role": "leader", "state": "running", "timeline": 3}
        peer = {"name": "pg-b", "role": "sync_standby", "timeline": 3, "state": "streaming"}
        other = {"name": "pg-c", "role": "replica", "timeline": 3, "state": "streaming",
                 "tags": {"nofailover": True, "nosync": mode == "strict_sync"}}
        if case == "timeline":
            peer["timeline"] = 2
        if case == "missing_timeline":
            del peer["timeline"]
        if case == "stopped":
            peer["state"] = "stopped"
        if case == "restart":
            peer["scheduled_restart"] = {"schedule": "soon"}
        if case == "duplicate":
            other["name"] = "pg-b"
        if case == "second_leader":
            other["role"] = "leader"
        if case == "eligible_third":
            other["tags"]["nofailover"] = False
        if case == "excluded":
            peer["tags"] = {"nofailover": True}
        if case == "not_sync":
            peer["role"] = "replica"
        posts = []

        def rest(endpoint, auth=None, payload=None, timeout=None):
            if endpoint == "/cluster":
                return json.dumps({"scope": "test", "members": [leader, peer, other]})
            if endpoint in ("/primary", "/patroni"):
                return json.dumps({"timeline": 4 if case == "changed" and posts else 3, "role": "primary", "state": "running", "pause": case == "paused",
                                   "tags": leader.get("tags", {}), "database_system_identifier": system})
            assert auth == admin
            posts.append(endpoint)
            if endpoint == "/reload":
                leader["tags"] = json.loads(path.read_text())["tags"]
                assert leader["tags"]["nofailover"]
            else:
                assert endpoint == "/switchover" and leader["tags"]["nofailover"]
                assert payload == {"leader": "pg-a", "candidate": "pg-b"}

        cur.fetchone.side_effect = [(system, False, "off", case != "no_tls"), ("0/999",)]
        cur.fetchall.return_value = [("pg-b", "async" if case == "async" else "sync", True, case != "lag"),
                                     ("pg-b" if case == "duplicate_sender" else "pg-c", "async", case != "no_stream", True)]
        sys.argv = ["", system, "pg-a", "switch", "pg-a", "pg-b", mode, ""]
        with patch("pathlib.Path", side_effect=[path, directory]), patch("time.monotonic", side_effect=[0, 0, 30]):
            try:
                exec(script, {"rest": rest, "sys": sys, "json": json})
            except SystemExit as err:
                assert err.code == 1
            return posts


for case in ("paused", "no_tls", "duplicate", "second_leader"):
    assert exercise(case) == [], case
for case in ("lag", "async", "not_sync", "excluded", "timeline", "missing_timeline", "stopped",
             "restart", "eligible_third", "duplicate_sender", "no_stream", "changed"):
    assert exercise(case) == ["/reload"], case
assert exercise("ok") == ["/reload", "/switchover"]
assert exercise("async", "async") == ["/reload", "/switchover"]
