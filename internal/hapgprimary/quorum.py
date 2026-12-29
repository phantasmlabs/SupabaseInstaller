# Only run in a pinned local member. Read the registry and leader in one
# linearizable etcd transaction. No Patroni cache can stand in for quorum.
import psycopg2


def require(ok):
    if not ok:
        sys.exit(1)


def snapshot(scope, suffixes):
    tls = "/run/supabase-ha/tls/"
    context = ssl.create_default_context(cafile=tls + "server-ca.crt")
    context.load_cert_chain(tls + "client.crt", tls + "client.key")
    keys = [base64.b64encode(("/service/" + scope + "/" + s).encode()).decode() for s in suffixes]
    body = json.dumps({"success": [{"request_range": {"key": k, "serializable": False}} for k in keys]})
    for host in ("dcs-a", "dcs-b", "dcs-c"):
        conn = http.client.HTTPSConnection(host, 2379, context=context, timeout=1)
        try:
            conn.request("POST", "/v3/kv/txn", body, {"Content-Type": "application/json"})
            response = conn.getresponse()
            if response.status != 200:
                continue
            value = json.loads(response.read(262144))
            require(value["succeeded"] is True and len(value["responses"]) == len(keys))
            rows = []
            for key, result in zip(keys, value["responses"]):
                page = result["response_range"]
                items = page.get("kvs", [])
                require(not page.get("more") and int(page.get("count", 0)) == len(items) <= 1)
                require(not items or items[0]["key"] == key)
                rows.append(items[0] if items else None)
            return int(value["header"]["cluster_id"]), rows
        except (OSError, http.client.HTTPException):
            continue
        finally:
            conn.close()
    sys.exit(1)


def leader_term(cluster, row, alias):
    require(row and base64.b64decode(row["value"], validate=True) == alias.encode())
    return cluster, int(row["create_revision"]), int(row["lease"])


def quorum(scope, alias):
    cluster, (leader,) = snapshot(scope, ["leader"])
    return leader_term(cluster, leader, alias)
