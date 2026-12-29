# Installed on tmpfs as Patroni's pre_promote hook. This program can read
# etcd only. Patroni itself acquires and releases its native leader lease.
import base64
import http.client
import json
import ssl
import sys
import time


def check(ok):
    if not ok:
        raise RuntimeError("unconfirmed promotion")


def encode(value):
    return base64.b64encode(value.encode()).decode()


def read(cluster, keys):
    tls = "/run/supabase-ha/tls/"
    ctx = ssl.create_default_context(cafile=tls + "server-ca.crt")
    ctx.load_cert_chain(tls + "client.crt", tls + "client.key")
    body = json.dumps({"success": [{"request_range": {"key": encode(k), "revision": str(r)}}
                                   for k, r in keys]})
    for host in ("dcs-a", "dcs-b", "dcs-c"):
        conn = http.client.HTTPSConnection(host, 2379, context=ctx, timeout=1)
        try:
            conn.request("POST", "/v3/kv/txn", body, {"Content-Type": "application/json"})
            response = conn.getresponse()
            if response.status != 200:
                continue
            txn = json.loads(response.read(262144))
            check(txn["succeeded"] and int(txn["header"]["cluster_id"]) == cluster)
            check(len(txn["responses"]) == len(keys))
            rows = []
            for (key, _), res in zip(keys, txn["responses"]):
                page = res["response_range"]
                items = page.get("kvs", [])
                check(not page.get("more") and int(page.get("count", 0)) == len(items) <= 1)
                if items:
                    check(items[0]["key"] == encode(key))
                rows.append(items[0] if items else None)
            return int(txn["header"]["revision"]), rows
        except (OSError, http.client.HTTPException):
            continue
        finally:
            conn.close()
    raise RuntimeError("no DCS quorum")


def validate(ticket, won):
    check(time.time_ns() < ticket["until"])
    prefix = "/service/" + ticket["scope"] + "/"
    marker = "/supabase-manager/failover/" + ticket["scope"] + "/" + str(ticket["previous"])
    keys = [(marker, 0)] + [(prefix + k, 0) for k in ("initialize", "leader", "config", "maintenance", "failover")]
    if ticket["seat"] == "A" or ticket.get("rejoined") is True:
        check((ticket.get("rejoined") is True) != (ticket.get("managed") is True))
        keys.append((prefix + "members/pg-" + ticket["seat"].lower(), 0))
    revision, rows = read(ticket["cluster"], keys)
    grant, init, leader, config, maintenance, failover = rows[:6]
    if ticket["seat"] == "A" or ticket.get("rejoined") is True:
        member = rows[6]
        check(member and int(member["lease"]) == ticket["member_lease"] > 0)
        minimum = 0
        if ticket.get("rejoined"):
            minimum = ticket.get("joined_revision", ticket["previous"])
            check(0 < minimum <= ticket["previous"])
            if minimum != ticket["previous"]:
                check(ticket["member_created"] < ticket["previous"])
        check(minimum < int(member["create_revision"]) == ticket["member_created"] < ticket["deleted"])
    check(not maintenance and not failover and init["value"] == encode(ticket["system"]))
    check(int(grant["create_revision"]) == int(grant["mod_revision"]) == ticket["reserved"])
    check(grant["value"] == encode(ticket["seat"] + ":" + str(ticket["deleted"])))
    cfg = json.loads(base64.b64decode(config["value"], validate=True))
    check(cfg.get("pause", False) is False and int(config["mod_revision"]) <= ticket["reserved"])
    if ticket["strict"]:
        check(cfg["synchronous_mode"] is True and cfg["synchronous_mode_strict"] is True
              and cfg["synchronous_node_count"] == 1)
    if won:
        check(leader["value"] == encode("pg-" + ticket["seat"].lower()) and int(leader["lease"]) > 0)
        end = int(leader["create_revision"])
        check(ticket["reserved"] < end <= revision)
    else:
        check(leader is None)
        end = revision + 1
    # Inspect every revision since the independent reservation. Once the
    # lock has changed hands, a second election cannot reuse this grant.
    check(0 <= end - ticket["reserved"] - 1 <= 96)
    if end > ticket["reserved"] + 1:
        _, history = read(ticket["cluster"], [(prefix + "leader", r)
                                              for r in range(ticket["reserved"] + 1, end)])
        check(not any(history))
    again, current = read(ticket["cluster"], keys)
    check(again >= revision and current[:6] == rows[:6] and time.time_ns() < ticket["until"])
    if ticket["seat"] == "A" or ticket.get("rejoined") is True:
        # Patroni updates the member status during promotion. Require the
        # same lease and creation revision, not an unchanged status payload.
        check(current[6] and current[6]["lease"] == member["lease"]
              and current[6]["create_revision"] == member["create_revision"])


if __name__ == "__main__":
    with open("/run/supabase-ha/election.json") as f:
        grant = json.load(f)
    with open("/run/supabase-ha/election.used", "x") as f:
        f.write(str(grant["reserved"]))
    validate(grant, True)
    with open("/run/supabase-ha/election.ready", "x") as f:
        f.write(str(grant["reserved"]))
    check(time.time_ns() < grant["until"])
