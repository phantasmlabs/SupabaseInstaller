import json
import base64
from pathlib import Path
import time

guard = {"__name__": "test"}
exec(Path("promotion_local_guard.py").read_text(), guard)
encode = guard["encode"]
ticket = dict(previous=100, deleted=105, reserved=110, cluster=9, scope="demo", seat="B",
              system="123", strict=True, until=time.time_ns() + 5_000_000_000)
config = dict(synchronous_mode=True, synchronous_mode_strict=True, synchronous_node_count=1)
leader = dict(value=encode("pg-b"), lease="35", create_revision="113")
grant = dict(value=encode("B:105"), create_revision="110", mod_revision="110")
rows = [grant, dict(value=encode("123")), None,
        dict(value=encode(json.dumps(config)), mod_revision="65"), None, None]
history = [None, None]


def read(cluster, keys):
    assert cluster == 9
    if keys[0][1]:
        assert keys == [("/service/demo/leader", i) for i in (111, 112)]
        return 114, history
    assert keys[0] == ("/supabase-manager/failover/demo/100", 0)
    return (114 if rows[2] else 112), rows


guard["read"] = read
validate = guard["validate"]
validate(ticket, False)
rows[2] = leader
validate(ticket, True)


def reject(q=ticket, won=True):
    try:
        validate(q, won)
    except RuntimeError:
        return
    raise AssertionError("unsafe election")


reject(won=False)
reject(dict(ticket, until=0))
reject(dict(ticket, seat="C"))
for i, replacement in ((0, dict(grant, mod_revision="111")), (1, dict(value=encode("124"))),
                       (2, dict(leader, lease="0")), (2, dict(leader, value=encode("pg-c"))),
                       (3, dict(rows[3], mod_revision="111")),
                       (3, dict(rows[3], value=encode(json.dumps(dict(config, pause=True))))),
                       (4, {"value": "maintenance"}), (5, {"value": "failover"})):
    saved, rows[i] = rows[i], replacement
    reject()
    rows[i] = saved
history[0] = leader
reject()

# Exercise the actual reload, hook and receipt flow without a Docker daemon.
from contextlib import redirect_stdout
from io import StringIO
from tempfile import TemporaryDirectory
from types import SimpleNamespace
from unittest.mock import MagicMock

ticket.update(boot=76, lsn=500, timeline=7)
history[0] = None


def simulate(stale=False):
    alias = "pg-" + ticket["seat"].lower()
    rows[2] = None
    with TemporaryDirectory() as folder:
        root = Path(folder)
        path = root / "patroni.json"
        auth = {"username": "admin", "password": "fixture"}
        cfg = {"name": alias, "scope": "demo", "tags": {"nofailover": True, "noloadbalance": True},
               "postgresql": {"authentication": {"superuser": auth}}, "restapi": {"authentication": auth}}
        if alias == "pg-a":
            cfg["tags"].update(noloadbalance=False, nosync=False)
        path.write_text(json.dumps(cfg))
        script = Path("promotion_local.py").read_text().replace("/run/supabase-ha", folder)
        hook = Path("promotion_local_guard.py").read_text().replace("/run/supabase-ha", folder)
        hook = hook.replace("def validate(ticket, won):", "read = fixture_read\ndef validate(ticket, won):")
        script = script.replace('{"__name__": "check"}', '{"__name__": "check", "fixture_read": fixture_read}')
        pg = MagicMock()
        cursor = pg.connect.return_value.cursor.return_value.__enter__.return_value
        cursor.fetchone.return_value = ("123", True, "on", True, "not paused", 7, 500, 75 if stale else 76)

        def rest(endpoint, credentials=None):
            if endpoint == "/reload":
                changed = json.loads(path.read_bytes())
                assert credentials == auth and not changed["tags"]["nofailover"]
                assert changed["postgresql"]["pre_promote"] == "python3 -I -B " + folder + "/election.py"
                rows[2] = leader
                exec((root / "election.py").read_text(), {"__name__": "__main__", "fixture_read": read})
            elif endpoint == "/cluster":
                return json.dumps(dict(scope="demo", members=[dict(role="leader", name=alias, timeline=8, state="running")]))
            elif rows[2]:
                return json.dumps(dict(role="primary", state="running", timeline=8, database_system_identifier="123",
                                       patroni=dict(scope="demo", name=alias)))
            else:
                return json.dumps(dict(role="replica", database_system_identifier="123", timeline=7, tags=cfg["tags"],
                                       patroni=dict(scope="demo", name=alias)))

        attempts = []
        def snapshot(scope, keys):
            assert scope == "demo" and keys == ["members/" + alias]
            attempts.append(alias)
            status = dict(role="replica" if len(attempts) == 1 else "primary", state="running", timeline=8)
            return 9, [{"lease":"31", "value":encode(json.dumps(status))}]

        output = StringIO()
        with redirect_stdout(output):
            try:
                exec(script, dict(sys=SimpleNamespace(argv=["", json.dumps(ticket), alias]), json=json,
                                  require=guard["check"], psycopg2=pg, REPLICA_QUERY="probe",
                                  GUARD=hook, fixture_read=read, rest=rest, snapshot=snapshot, base64=base64))
            except RuntimeError:
                assert stale and json.loads(path.read_bytes()) == cfg
                return
        assert not stale and len(attempts) == 2 and output.getvalue() == "promoted\n"


simulate(True)
simulate()

# The original managed A may predate B's term. A replacement may not.
ticket.update(seat="A", managed=True, rejoined=False, member_created=80, member_lease=31)
grant["value"] = encode("A:105")
leader["value"] = encode("pg-a")
rows.append(dict(lease="31", create_revision="80"))
validate(ticket, True)
reject(dict(ticket, member_lease=32))
reject(dict(ticket, managed=False))
reject(dict(ticket, managed=False, rejoined=True))
reject(dict(ticket, rejoined=True))
simulate()
