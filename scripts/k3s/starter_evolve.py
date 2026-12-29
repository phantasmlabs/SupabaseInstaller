"""Strict two-copy V3 evolution. Caller holds the original checkpoint.locked lock."""
from datetime import datetime, timezone
import json

import compute_nodes
from compute import require, pin
import core_pg
import v3
import v3_evolve as evolution
import v3_sync

ROLE = "supabase-manager.io/starter-role"
ETCD = "node-role.kubernetes.io/etcd"


def live_witness(call, layout, *, now=None):
    """Require a recent kubelet heartbeat pinned to C, in addition to API readiness.

    NodeReady can be cached for a full node-monitor grace period. A lease is
    neither an etcd vote nor a substitute for the writer fence.
    """
    node = layout["witness"]
    require(node and node.get("uid"), "independent witness required for failover")
    raw = call("get", "--raw=/apis/coordination.k8s.io/v1/namespaces/kube-node-lease/leases/"+node["name"])
    obj = json.loads(raw)
    meta, spec = obj.get("metadata", {}), obj.get("spec", {})
    owners = meta.get("ownerReferences", [])
    duration = spec.get("leaseDurationSeconds")
    require(obj.get("kind") == "Lease" and meta.get("name") == node["name"]
            and meta.get("namespace") == "kube-node-lease" and not meta.get("deletionTimestamp")
            and len(owners) == 1 and owners[0].get("kind") == "Node"
            and owners[0].get("name") == node["name"] and owners[0].get("uid") == node["uid"]
            and spec.get("holderIdentity") == node["name"] and type(duration) is int
            and duration > 0 and isinstance(spec.get("renewTime"), str),
            "invalid witness lease")
    renewed = datetime.fromisoformat(spec["renewTime"].replace("Z", "+00:00"))
    require(renewed.tzinfo is not None and
            -2 <= ((now or datetime.now(timezone.utc)) - renewed).total_seconds() < min(duration, 25),
            "witness heartbeat expired")


def guard(call, layout, operation, *, offline=None, allow_pair=False):
    inventory = checked_voters(call, layout, operation, offline=offline, allow_pair=allow_pair)
    labels = inventory[layout["replicas"][0]["name"]][1]["metadata"]["labels"]
    return layout["starterRole"] == "mixed" and labels.get("supabase-manager.io/compact-mixed") == "true"


def checked_voters(call, layout, operation, *, offline=None, allow_pair=False):
    """Pin voting membership and require a live independent witness on every tick."""
    require(layout["starterRole"] in ("standby", "mixed") and len(layout["replicas"]) == 1,
            "invalid starter layout")
    db, peer, witness = layout["db"], layout["replicas"][0], layout["witness"]
    members = [(db, None), (peer, layout["starterRole"])]
    if witness is None:
        require(allow_pair and offline is None, "independent witness required for failover")
    else:
        members.append((witness, "witness"))
    expected = {n["name"] for n, _ in members}
    inventory = {n["name"]: (n, obj) for n, obj in compute_nodes._inventory(call)}
    voters = {k for k, (_, obj) in inventory.items() if ETCD in obj["metadata"]["labels"]}
    require(voters == expected and all(len({n[key] for n, _ in members}) == len(members)
                                       for key in ("name", "ip", "uid")),
            "requires distinct K3s etcd members")
    for node, role in members:
        live, obj = inventory[node["name"]]
        require(live["ip"] and pin(live) == pin(node) and
                (live["ready"] or node is not witness and node["name"] == offline)
                and not live["cordoned"], "starter voter unavailable or replaced")
        if role:
            labels = obj["metadata"]["labels"]
            require(labels.get(ROLE) == role and labels.get("supabase-manager.io/project") == operation,
                    "starter role or ownership changed")
        if role == "witness":
            require(any(t["key"] == ROLE and t["effect"] == "NoSchedule" and t.get("value") == role
                        for t in obj["spec"].get("taints", [])), "witness not isolated")
    require(call("get", "--raw=/readyz").strip() == b"ok", "control plane not ready")
    return inventory


def start(call, journal, standby, witness, role="standby", preview=False, *, registration=None):
    r = journal.read()
    require(not (r or {}).get("evolution",{}).get("ha",{}).get("realtimePair"),
            "return Realtime to its registered singleton before changing voters")
    require(r and r.get("installed") and r["identity"].get("single") and
            role in ("standby", "mixed"), "installed V3 single required")
    source = r["identity"]
    nodes = {n["name"]: n for n in compute_nodes.discover(call)}
    def member(name):
        require(name in nodes, "missing voter")
        return {k: nodes[name][k] for k in ("name", "uid", "ip")}
    target = dict(source, starterRole=role, witness=member(witness) if witness is not None else None, replicas=[member(standby)])
    del target["single"]
    if guard(call, target, r["operation"], allow_pair=True):
        target["compactMixed"] = True
    target["replicationHBA"] = v3_sync.hba(call, target)
    old = r.get("evolution")
    if registration is not None:
        require(old and old["phase"]=="complete" and role=="mixed" and witness and
                old["ha"]["identity"]==dict(target,witness=None) and "pairedController" not in r,
                "expected original pair before controller binding")
    if old and old["phase"] != "cancelled":
        ha = old["ha"]
        if (old["phase"] == "complete" and witness is not None and
                ha["identity"] == dict(target, witness=None)):
            # Only add the new voter. Keep both pinned copies, WAL state and audited snapshot.
            db = ha["database"]
            state = db["failover"]
            require(ha.get("installed") and not ha.get("migration") and db["replication"]["synchronous"]
                    and state["phase"] == "watch" and state["generation"] == 0 and not state.get("armed")
                    and state["anchor"] == target["db"] and state["followers"] == target["replicas"],
                    "invalid two-copy state")
            if preview:
                return dict(stage="preview", target=target, freeze=False)
            if registration is not None:
                # Publish the paired controller and third voter in one journal
                # write. An interrupted activation cannot run the legacy watch.
                registration(r,target)
            ha["identity"] = target
            journal.write(r)
            return dict(stage="complete")
        require(old["ha"]["identity"] == target, "different evolution already recorded")
        return dict(stage=old["phase"]) if preview else evolution.resume(call, journal)
    writer, data = evolution._guard(call, r)
    require("stream.pass" in data and not core_pg.sql(call, writer["primary"], "supabase_admin",
            "SHOW synchronous_standby_names"), "unexpected initial streaming state")
    if preview:
        return dict(stage="preview", target=target, freeze=True)
    evolution.begin(journal,r,target,{},writer)
    return evolution.resume(call, journal)


def tick(call, journal, transport=None):
    active = evolution.active(journal)
    require(active.read()["identity"].get("starterRole"), "starter evolution not complete")
    return v3.reconcile(call, active, transport)
