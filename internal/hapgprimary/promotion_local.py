# Only the selected, pinned member is allowed to contend. Native Patroni
# promotion remains subject to its own election rules and pre_promote hook.
import os
from pathlib import Path
import tempfile
import time

ticket = json.loads(sys.argv[1])
alias = sys.argv[2]
directory = Path("/run/supabase-ha")
path = directory / "patroni.json"
cfg = json.loads(path.read_bytes())
require(cfg["name"] == alias == "pg-" + ticket["seat"].lower() and cfg["scope"] == ticket["scope"])
require(cfg["tags"].get("nofailover") is True and not cfg["tags"].get("nosync"))
if ticket.get("rejoined") is True:
    require(cfg["postgresql"].get("pre_promote") == "/bin/false")
    require(cfg["tags"] == {"nofailover": True, "noloadbalance": True})
elif ticket.get("managed") is True:
    require(alias == "pg-a" and "pre_promote" not in cfg["postgresql"])
    require(cfg["tags"] == {"nofailover": True, "noloadbalance": False, "nosync": False})
else:
    require(alias != "pg-a" and "pre_promote" not in cfg["postgresql"])
require(not (directory / "election.used").exists())
auth = cfg["postgresql"]["authentication"]["superuser"]
conn = psycopg2.connect(host=alias, hostaddr="127.0.0.1", dbname="postgres",
                        user=auth["username"], password=auth["password"],
                        sslmode="verify-full", sslrootcert=str(directory / "tls/pg-ca.crt"),
                        connect_timeout=2, options="-c statement_timeout=1500 -c default_transaction_read_only=on")
with conn, conn.cursor() as cur:
    cur.execute(REPLICA_QUERY)
    row = cur.fetchone()
    require(row[:6] == (ticket["system"], True, "on", True, "not paused", ticket["timeline"]))
    require(int(row[6]) == ticket["lsn"] and row[7] == ticket["boot"])
conn.close()
status = json.loads(rest("/patroni"))
require(status["patroni"]["scope"] == ticket["scope"] and status["patroni"]["name"] == alias)
require(status["role"] == "replica" and status["timeline"] == ticket["timeline"])
require(str(status["database_system_identifier"]) == ticket["system"])
require(status.get("tags", {}).get("nofailover") is True and not status["tags"].get("nosync"))
require(not any(status.get(key) for key in ("pause", "scheduled_restart", "pending_restart", "watchdog_failed")))
owner = path.stat()
for name, content in (("election.json", sys.argv[1]), ("election.py", GUARD)):
    with (directory / name).open("x") as out:
        os.fchmod(out.fileno(), 0o600)
        os.fchown(out.fileno(), owner.st_uid, owner.st_gid)
        out.write(content)
guard = {"__name__": "check"}
exec(GUARD, guard)
guard["validate"](ticket, False)
cfg["postgresql"]["pre_promote"] = "python3 -I -B /run/supabase-ha/election.py"
cfg["tags"]["nofailover"] = False
with tempfile.NamedTemporaryFile(mode="w", dir=directory, delete=False) as out:
    json.dump(cfg, out)
    os.fchown(out.fileno(), owner.st_uid, owner.st_gid)
require(time.time_ns() < ticket["until"])
os.replace(out.name, path)
rest("/reload", cfg["restapi"]["authentication"])
while time.time_ns() < ticket["until"]:
    state = json.loads(rest("/patroni"))
    require(state["patroni"]["scope"] == ticket["scope"] and state["patroni"]["name"] == alias)
    require(str(state["database_system_identifier"]) == ticket["system"])
    require(not any(state.get(key) for key in ("pause", "scheduled_restart", "watchdog_failed")))
    if state["role"] in ("primary", "master") and state["state"] == "running":
        cluster = json.loads(rest("/cluster"))
        require(cluster["scope"] == ticket["scope"] and not cluster.get("pause"))
        leaders = [m for m in cluster["members"] if m["role"] == "leader"]
        require(not leaders or len(leaders) == 1 and leaders[0]["name"] == alias)
        if (state.get("timeline", 0) <= ticket["timeline"] or not leaders or
                leaders[0].get("timeline") != state["timeline"] or leaders[0].get("state") != "running"):
            time.sleep(.15)
            continue
        require((directory / "election.ready").read_text() == str(ticket["reserved"]))
        # /cluster labels the holder of the lease as leader before the
        # member heartbeat necessarily publishes its primary role. Wait
        # within the original grant, without repeating the promotion.
        cluster_id, (member,) = snapshot(ticket["scope"], ["members/" + alias])
        require(cluster_id == ticket["cluster"] and member and int(member["lease"]) != 0)
        record = json.loads(base64.b64decode(member["value"], validate=True))
        if (record.get("role") not in ("primary", "master") or record.get("state") != "running"
                or record.get("timeline") != state["timeline"]):
            time.sleep(.15)
            continue
        guard["validate"](ticket, True)
        print("promoted")
        break
    time.sleep(.15)
else:
    sys.exit(1)
