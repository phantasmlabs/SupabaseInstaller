"""Retire one registered K3s server at a time. Never infer ownership from IP alone."""
import json
import re

import compute
from compute import require
import cores
import ecs

ETCD = b"""set -eu
p=/var/lib/rancher/k3s/server/tls/etcd
exec etcdctl --endpoints=https://127.0.0.1:2379 --cacert="$p/server-ca.crt" --cert="$p/client.crt" --key="$p/client.key" --write-out=json "$@"
"""
STOP = b"""set -eu
ip -o -4 addr show | awk '{print $4}' | cut -d/ -f1 | grep -Fxq "$1"
systemctl disable --now k3s
test "$(systemctl is-enabled k3s || :)" = disabled
test "$(systemctl is-active k3s || :)" = inactive
echo stopped
"""


def membership(run, anchor):
    body = json.loads(run(anchor, ["member","list"], ETCD))
    peers = {}
    for member in body["members"]:
        url, = member["peerURLs"]
        address = re.fullmatch(r"https://([0-9.]+):2380",url)
        require(address and member["name"] and not member.get("isLearner") and
                type(member["ID"]) is int and member["ID"]>0 and address[1] not in peers,
                "ambiguous member or learner")
        peers[address[1]] = format(member["ID"],"x")
    header = body["header"]
    require(len(set(peers.values()))==len(peers) and peers[anchor["ip"]]==format(header["member_id"],"x"),
            "etcd client is not on the anchor")
    return dict(cluster=header["cluster_id"], peers=peers)


def validate_members(initial, active, actual):
    expected = {node["ip"]:initial["peers"][node["ip"]] for node in active}
    require(len(expected)==len(active) and actual==dict(cluster=initial["cluster"],peers=expected),
            "etcd membership changed")


def remove_object(call, obj, path):
    meta = obj["metadata"]
    options = dict(apiVersion="v1",kind="DeleteOptions",
                   preconditions={k:meta[k] for k in ("uid","resourceVersion")})
    call("delete","--raw="+path,"-f","-",body=json.dumps(options).encode())


def drained(call, obj, owner, namespace):
    compute.nodes._storage(call,obj)
    pods = compute.nodes.topology._items(call,"pods","--all-namespaces",
        "--field-selector","spec.nodeName="+obj["metadata"]["name"])
    # Only completed local fence probes may remain. Do not force-delete or evict unknown state.
    for pod in pods:
        meta = pod["metadata"]
        require(meta["namespace"]==namespace and meta.get("annotations",{}).get("supabase-manager.io/elastic-install")==owner
                and meta["name"].endswith("-fence") and pod["status"]["phase"]=="Succeeded",
                "move workloads off the retiring core before retrying")


class Retirement(cores.CoreECS):
    """Accept a prior protection change only while reconciling the pinned release."""
    def _worker(self, row, operation, hostname, instance_id=None):
        protected = row.get("DeletionProtection")
        require(type(protected) is bool, "missing deletion protection")
        self.protected = protected
        try:
            return dict(super()._worker(row,operation,hostname,instance_id),protected=protected)
        finally:
            self.protected = True

    def confirm(self, member, releasing=False):
        row = self.inspect(member["operation"],member["name"],member["id"])
        inventory = self.inventory()
        if row is None:
            require(releasing and not inventory,"missing or ambiguous core")
            return None
        require(inventory==[dict(row,operation=member["operation"],hostname=member["name"])] and
                row["ip"]==member["ip"] and (releasing or (row["protected"] and row["status"]=="Running")),
                "core ownership or protection changed")
        if not releasing or row["protected"]:
            self.verify_disks(member["id"])
        return row

    def retire(self, member):
        row = self.confirm(member,True)
        if row is None:
            return True
        if row["protected"]:
            self._call("ModifyInstanceAttribute",InstanceId=member["id"],DeletionProtection="false")
            return False
        return (ecs.ECS.release(self,member["operation"],member["name"],member["id"],member["ip"]) and
                self.confirm(member,True) is None)
