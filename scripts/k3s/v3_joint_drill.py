"""Scheduled, opt-in rehearsal of the latest sealed Manager V3 joint point."""
import argparse
import copy
import datetime
import json
import os
from pathlib import Path
import re
import secrets
import shutil
import sys
import time
from types import SimpleNamespace

from compute import require, unique
import core_pg
import release
import v3_archive
import v3_joint
import v3_joint_assets as assets
from v3_manager_joint import Policy, identifier
import v3_recovery as recovery
import v3_restore


def now():
    return datetime.datetime.now(datetime.timezone.utc).isoformat().replace("+00:00", "Z")


def business(value):
    require(isinstance(value, dict) and type(value["rows"]) is int and value["rows"] >= 0
            and type(value["sessions"]) is int and value["sessions"] >= 0
            and all(re.fullmatch("[0-9a-f]{64}", value[k]) for k in ("rowsSHA256", "sessionsSHA256")),
            "approved business and session evidence required")
    return recovery.utc(value["lastConfirmedAt"])


def latest(policy):
    v3_archive._private(policy.catalog, True)
    points = [policy.point(identifier(p.name)) for p in policy.catalog.iterdir()]
    require(points, "no sealed recovery point")
    return max(points, key=lambda p: (recovery.utc(p["target"]), p["point"]))


class Drill:
    def __init__(self, op, report):
        self.ns = "sbi-drill-" + op
        self.report = report
        self.uid = self.pod = self.key = None

    def observe(self, call, live, a, proof):
        # Use one clock and one read-only source snapshot, never the timer host clock.
        require(all(proof[k] == self.report[k] for k in ("point","target","sha256")), "selected receipt changed")
        writer = live["database"]["failover"]["primary"]
        sql = ("BEGIN READ ONLY; SET LOCAL statement_timeout='45s'; SELECT json_build_array(("
               + recovery.CLOCK + ")," + v3_joint.query(a) + "); ROLLBACK;")
        stamp, observed = json.loads(core_pg.sql(call, writer, "supabase_admin", sql), object_pairs_hook=unique)
        require(observed["system"] == live["database"]["replication"]["identity"]["system"]
                and recovery.utc(proof["target"]) <= recovery.utc(stamp)
                and business(observed["references"]) <= recovery.utc(stamp), "source evidence conflict")
        self.report.update(simulatedFailureAt=stamp, lastConfirmedAt=observed["references"]["lastConfirmedAt"])

    def validate(self, doc):
        refs = doc["inventory"]["references"]
        recovered = business(refs)
        last = recovery.utc(self.report["lastConfirmedAt"])
        target = recovery.utc(doc["target"])
        require(recovered <= min(last, target), "recovered transaction outside window")
        self.report.update(recoveredConfirmedAt=refs["lastConfirmedAt"], rows=refs["rows"],
                           sessions=refs["sessions"], functionsSHA256=doc["functionVersion"],
                           rpoSeconds=(recovery.utc(self.report["simulatedFailureAt"])-target).total_seconds(),
                           transactionGapSeconds=(last-recovered).total_seconds())

    def check(self):
        obj = json.loads(self.call("get", "namespace/"+self.ns, "-o", "json"))
        m = obj["metadata"]
        require(self.uid and m["uid"] == self.uid and not m.get("deletionTimestamp")
                and m["annotations"]["sbi/drill"] == self.ns, "namespace replaced")

    def scoped(self, *args, **kwargs):
        # The original project remains the authority for JWT and database identity.
        self.check()
        return self.call("--namespace="+self.ns, *args, **kwargs)

    def prepare(self, call, record, secret, manifest):
        self.call, self.record = call, record
        def create(api, kind, name, **fields):
            obj = dict(apiVersion=api, kind=kind, metadata=dict(name=name, annotations={"sbi/drill":self.ns}),
                       **fields)
            send = call if kind == "Namespace" else self.scoped
            result = json.loads(send("create", "-f", "-", "-o", "json", body=assets.encoded(obj)))
            m = result["metadata"]
            require(m["name"] == name and m["uid"] and m["annotations"]["sbi/drill"] == self.ns
                    and (kind == "Namespace" or m["namespace"] == self.ns), "unexpected isolation resource")
            return result

        self.uid = create("v1", "Namespace", self.ns)["metadata"]["uid"]
        net = create("networking.k8s.io/v1", "NetworkPolicy", "deny-all",
                     spec=dict(podSelector={}, policyTypes=["Ingress", "Egress"]))
        require(set(net["spec"]["policyTypes"]) == {"Ingress","Egress"}
                and not net["spec"].get("ingress") and not net["spec"].get("egress")
                and not net["spec"]["podSelector"], "network policy changed")
        self.network = net["metadata"]["uid"]
        # Only project the sodium material needed for PITR. Never copy the JWT secret.
        data = {"sodium":secret["data"]["sodium"]}
        key = create("v1", "Secret", record["name"]+"-pg-keys", immutable=True, data=data)
        require(key["immutable"] is True and key["data"] == data, "recovery key changed")
        self.key = key["metadata"]["uid"]
        self.expected = manifest
        self.report.update(namespace=self.ns, namespaceUID=self.uid)
        return self.scoped

    def created(self, pod, uid):
        require(uid and pod == self.expected["metadata"]["name"], "unexpected restore pod")
        self.pod = (pod, uid)
        self.report.update(pod=pod, podUID=uid)
        obj = v3_restore._pod(self.scoped, self.record, pod)
        spec = obj["spec"]
        require(obj["metadata"]["uid"] == uid and obj["metadata"]["namespace"] == self.ns
                and not any(spec.get(k) for k in ("hostNetwork","hostPID","hostIPC","initContainers","ephemeralContainers"))
                and spec["automountServiceAccountToken"] is False and spec["nodeName"] == self.expected["spec"]["nodeName"]
                and all(spec["containers"][0][k] == self.expected["spec"]["containers"][0][k]
                        for k in ("image","command","env")), "unsafe recovery pod")

    def cleanup(self):
        if not self.uid:
            return
        self.check()
        v3_restore._cluster(self.call, self.record)
        if hasattr(self, "network"):
            network = json.loads(self.scoped("get","networkpolicy/deny-all","-o","json"))
            require(network["metadata"]["uid"] == self.network, "network policy replaced")
        if self.key:
            key = json.loads(self.scoped("get","secret/"+self.record["name"]+"-pg-keys","-o","json"))
            require(key["metadata"]["uid"] == self.key, "recovery key replaced")
        if self.pod:
            name, uid = self.pod
            local = dict(self.record, namespace=self.ns, identity=dict(self.record["identity"], namespaceUID=self.uid))
            v3_restore.cleanup(self.scoped, local, name, expected_uid=uid)
        require(not json.loads(self.scoped("get","pods","-o","json"))["items"], "foreign workload")
        options = dict(apiVersion="v1",kind="DeleteOptions",preconditions=dict(uid=self.uid))
        self.call("delete","--raw","/api/v1/namespaces/"+self.ns,"-f","-",body=assets.encoded(options))
        self.call("wait","--for=delete","namespace/"+self.ns,"--timeout=90s",timeout=100)


def run(call, policy, record, destinations, limits, *, docker=None):
    require(policy.cfg["references"], "explicit business SQL required")
    if docker is None:
        require(policy.target, "explicit recovery node required")
        layout = record["identity"]
        require(all(policy.target["node"] != node["name"] for node in [layout["app"],*layout.get("readers",[])]),
                "dedicated drill node required")
        require(isinstance(destinations,list) and destinations and len(set(destinations)) == len(destinations)
                and all(re.fullmatch("sbi-restore-[a-f0-9]{16,40}", b) and b != policy.cfg["bucket"]
                        for b in destinations), "invalid drill bucket pool")
    else:
        require(policy.target is None and destinations is None, "ambiguous recovery target")
    require(set(limits) == {"rpoSeconds","rtoSeconds"} and all(type(n) is int and n > 0 for n in limits.values()),
            "invalid recovery objectives")
    history = policy.cfg["repo"]/"drills"
    op = secrets.token_hex(16)
    with recovery.lock(history):
        for previous in history.iterdir():
            if re.fullmatch("[a-f0-9]{32}",previous.name):
                v3_archive._private(previous, True)
                old = json.loads(assets.private(previous/"report.json").read_bytes(),object_pairs_hook=unique)
                require(old["operation"] == previous.name and old["identity"] == policy.identity
                        and old["status"] in ("VERIFIED","FAILED"), "unresolved or foreign drill")
        path = history/op
        path.mkdir(mode=0o700)
        started = time.monotonic()
        report = dict(operation=op, identity=policy.identity, startedAt=now(), limits=limits, status="RUNNING")
        def save():
            v3_archive._publish(path/"report.json",lambda f:f.write(assets.encoded(report)))
        save()
        drill = Drill(op, report)
        output = policy.root/("restore-"+op)
        try:
            policy.phase = "point selection"
            proof = latest(policy)
            report.update(point=proof["point"],target=proof["target"],sha256=proof["sha256"])
            if docker is not None:
                report.update(backend="docker-v1")
                save()
                import v3_docker_drill
                v3_docker_drill.execute(call,policy,record,proof,drill,docker)
            else:
                policy.phase = "bucket reservation"
                bucket = next((b for b in destinations if not os.path.lexists(history/b)), None)
                require(bucket, "drill bucket pool exhausted")
                with (history/bucket).open("xb") as f:
                    f.write(op.encode())
                    f.flush()
                    os.fsync(f.fileno())
                # Do not alter the Manager's manual recovery destination.
                policy = copy.copy(policy)
                policy.target = dict(policy.target, destination=bucket)
                report.update(bucket=bucket)
                save()
                job = dict(operationId=op,point=proof["point"],scope="jointRestore")
                require(not os.path.lexists(output), "restore directory exists")
                try:
                    result = policy.run(call,record,job,drill=drill)
                    require(result["objects"]==proof["objects"],"object count changed")
                    policy.phase = "isolated cleanup"
                finally:
                    drill.cleanup()
                # Retain evidence and isolated object versions, not a live copy or plaintext credentials.
                shutil.rmtree(output)
            report.update(objects=proof["objects"],rtoSeconds=time.monotonic()-started,verifiedAt=now())
            report["withinObjectives"] = all(report[k] <= v for k,v in limits.items())
            if docker is not None:
                v3_docker_drill.verify_report(report,record["database"]["replication"]["identity"]["system"],docker[2])
                require(report["docker"]["evidence"].get("runtimePostgres")==proof.get("runtimePostgres"),
                        "signed Docker build does not match the recovery point")
            report["status"] = "VERIFIED"
        except BaseException:
            report.pop("withinObjectives",None)
            report.update(status="FAILED",phase=policy.phase)
            raise
        finally:
            report.update(finishedAt=now(),durationSeconds=time.monotonic()-started)
            save()
        return report


def main(argv):
    os.umask(0o077)
    p = argparse.ArgumentParser(description=__doc__,allow_abbrev=False)
    p.add_argument("--config",required=True,type=Path)
    a = p.parse_args(argv)
    try:
        cfg = json.loads(assets.private(a.config).read_bytes(),object_pairs_hook=unique)
        require(set(cfg)=={"state","repo","kubeconfig","profile","destinations","limits"}, "unexpected policy")
        state,repo = Path(cfg["state"]),Path(cfg["repo"])
        require(state.resolve()==state and repo.resolve()==repo, "invalid state or repository")
        v3_archive._private(repo,True)
        record = recovery.snapshot(state)
        kube = assets.private(Path(cfg["kubeconfig"]))
        bridge = SimpleNamespace(identity=recovery.bind(record),binding=record["identity"],
                                 state=state,repo=repo,kubeconfig=kube)
        policy = Policy(bridge,Path(cfg["profile"]))
        result = run(release.kubectl(str(kube),record["namespace"]),policy,record,cfg["destinations"],cfg["limits"])
        print(json.dumps(result))
        return 0 if result["withinObjectives"] else 2
    except Exception:
        print("V3 drill stopped. Check the private drill report and approved configuration.",file=sys.stderr)
        return 1
