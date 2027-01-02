"""One local project per socket. No arbitrary kubectl or cloud command forwarding."""
import argparse
import fcntl
import hmac
import json
import os
from pathlib import Path
import secrets
import socket
import socketserver
import stat
import subprocess
import sys
import threading
import time

sys.path.insert(0, str(Path(__file__).resolve().parent))
import aliyun_auto as auto
import aliyun_boot
from aliyun_console import private, read
import project_scaling
import project_lifecycle
import project_control
import project_departure
import project_network
import project_ha
import cluster_join
import ssh_deploy as ssh
from ssh_deploy import require


UNCONFIRMED_START = "Server joined. HA evolution or controller startup was not confirmed. Check the project journal before retrying."


def ess_request(args, req):
    # Only the fixed local controller may receive these requests. The client
    # cannot override the pool, identity, application or transport.
    require(req["action"] in ("essStatus", "essPlan", "essApply"))
    message = dict(req, cluster=args.cluster, namespace=args.namespace, application=args.project)
    with socket.socket(socket.AF_UNIX) as conn:
        conn.settimeout(120 if req["action"] == "essApply" else 65)
        conn.connect("/run/sbi-compute/project.sock")
        conn.sendall(json.dumps(message).encode() + b"\n")
        with conn.makefile("rb") as stream:
            line = stream.readline(16385)
        require(len(line) <= 16384 and line.endswith(b"\n"))
        reply = json.loads(line)
        if reply.get("blocked"):
            messages = {
                "budget": "Insufficient budget for an additional worker through month end.",
                "cloud": "ESS configuration check failed. Verify the empty group, RAM access and current quote before retrying.",
                "busy": "Pause scaling and wait for an empty worker group before changing instance type.",
            }
            raise ssh.CheckFailure(messages.get(reply.get("reason"), "The ESS policy or group changed. Refresh and preview again."))
        require(set(reply) == {"ess"} and isinstance(reply["ess"], dict))
        return reply["ess"]


def placement(args):
    try:
        require(cluster_join._guard(args, "placementCheck") is True)
    except (ValueError, OSError) as exc:
        raise ssh.CheckFailure("Check REST and Functions readiness, replica limits and database connection capacity. Worker-managed deployments require a signed placement change.") from exc


def starter(args):
    if getattr(args, "guard_socket", None):
        try:
            result = cluster_join._guard(args, "starterStatus")
            if isinstance(result, dict) and "phase" in result:
                return result
        except (ValueError, OSError):
            pass
    return dict(phase="unavailable", available=False, synchronous=False, automatic=False,
                message="Unable to verify the HA controller and project journal.")


def check_role(args, target):
    role = target.get("role","worker")
    require(role in ("worker","witness","mixed","standby"))
    if role != "worker":
        info = starter(args)
        phase = info["phase"]
        if role == "witness":
            allowed = ((phase == "single" and info.get("witnessFirst")) or
                       (phase == "awaiting-witness" and info.get("standby") and info.get("synchronous")))
        else:
            allowed = phase in ("single","awaiting-standby") and not info.get("standby")
        if not info["available"] or not allowed:
            raise ssh.CheckFailure(info.get("message") or "Check HA membership. Add a data server and verify synchronization before the witness.")
    if role in ("worker","mixed"):
        placement(args)


class Console:
    def __init__(self, args):
        self.args = args
        self.lock = threading.RLock()
        self.control = project_control.local()
        self.nonce = secrets.token_bytes(32)
        self.ha_auth = b""
        self.binding = dict(cluster=args.cluster, namespace=args.namespace, project=args.project,
                            id="ha.k3s-"+args.operation)
        self.path = args.state/"join.json"
        self.scaling = project_scaling.Controller(self)
        self.record = read(self.path) if self.path.exists() else dict(phase="idle")
        if self.record["phase"] == "planned" and self.record.get("plan",{}).get("provider") != "ssh":
            self.save(dict(phase="idle"))
        if self.record["phase"] == "draining":
            self.save(dict(self.record,phase="failed",progress="",error="Withdrawal interrupted. Refresh and retry this worker."))
        if self.record["phase"] == "joining":
            self.save(dict(phase="failed", error="Join interrupted. Check the cluster nodes before retrying."))

    def save(self, record):
        auto.save(self.path, record)
        self.record = record

    def status(self, nodes, live=None):
        phase = self.record["phase"]
        result = dict(cluster=self.args.cluster, nodes=nodes, busy=phase in ("joining","draining"),
                      ssh=True, aliyun=False, phase=phase)
        result["starter"] = live or starter(self.args)
        if "haStage" in self.record:
            result.update(haStage=self.record["haStage"], progress=self.record.get("progress",""))
        for node in nodes:
            if node["name"] == result["starter"].get("primary"):
                node["role"] = "primary"
            elif node["name"] == result["starter"].get("standby") and not node.get("role"):
                node["role"] = "mixed"
        if phase in ("draining","drained"):
            result["progress"] = self.record["progress"]
        if phase=="failed" and self.record.get("stopped"):
            result["resumeUID"] = self.record["node"]["uid"]
        if phase == "planned":
            field = "haPlan" if "haPlan" in self.record else "plan"
            result[field] = self.record[field]
            result["progress"] = self.record.get("progress","")
        if phase == "failed":
            result["error"] = self.record["error"]
        return result

    def credentials_tag(self, record, keys):
        # A changed C key must fail before B joins. Keep even the comparison
        # tag in memory only and expire pending combined plans on restart.
        data = json.dumps([record,keys], sort_keys=True, separators=(",",":")).encode()
        return hmac.digest(self.nonce, data, "sha256")

    def ha_request(self, req, nodes, binding):
        apply = req["action"] == "haApply"
        require(set(req) == ({"action", "targets", "approval"} if apply else {"action", "targets"}))
        require(isinstance(req["targets"], list) and len(req["targets"]) in (1, 2))
        targets, keys = [], {}
        for item in req["targets"]:
            require(set(item) == {"role","host","port","user","fingerprint","privateKey"})
            target = {k:v for k,v in item.items() if k != "privateKey"}
            require(isinstance(item["privateKey"], str) and 64 < len(item["privateKey"]) < 32768)
            targets.append(target)
            keys[target["role"]] = item["privateKey"]
        roles = [t["role"] for t in targets]
        require(roles in (["mixed", "witness"], ["witness"]))
        cluster_join._validate_hosts(self.args, targets)
        live = starter(self.args)
        project_ha.ready_for(roles, live)
        if len(roles) == 1:
            project_ha.check(any(n["name"] == live["standby"] and n["role"] == "mixed" and n["ready"]
                                 for n in nodes), "Standard ingress needs a Ready mixed node.")
        else:
            placement(self.args)
        members = sorted([n["ip"], n["name"], n["uid"]] for n in nodes)
        if apply:
            record = self.record
            plan = record.get("haPlan", {})
            require(record["phase"] == "planned" and plan and record["binding"] == binding
                    and record["members"] == members and targets == plan["targets"]
                    and time.time() < plan["expires"] and secrets.compare_digest(plan["approval"], req["approval"])
                    and secrets.compare_digest(self.ha_auth, self.credentials_tag(record, keys)))
            self.ha_auth = b""
            self.ha_snapshot = (nodes, live)
            self.save(dict(phase="joining", haStage=roles[0], progress="Checking Elastic HA deployment."))
            threading.Thread(target=self.execute_ha, args=(record,keys), daemon=True).start()
            return self.status(nodes, live)
        steps, notices = {}, []
        peers = list(nodes)
        for target in targets:
            role = target["role"]
            report = {"networkPreview": True} if project_network.configured() else {}
            name = cluster_join.preview(self.args, target, keys[role], report=report,
                                        future_witness=role=="witness" and "mixed" in roles)
            project_ha.check(all(n["name"] != name for n in peers), "Use distinct node hostnames.")
            network = project_network.plan(peers, target)
            notice = project_network.notice(network, target, report)
            if notice:
                notices.append(role.title()+": "+notice[:116])
            steps[role] = dict(target=target, hostname=name, network=network, upgradePair=True)
            peers.append(dict(name=name, ip=target["host"], control=True, uid="pending-mixed"))
        plan = dict(targets=targets, approval=secrets.token_hex(32), expires=int(time.time())+900)
        self.save(dict(phase="planned", haPlan=plan, binding=binding, steps=steps, members=members,
                       progress=" ".join(notices)))
        self.ha_auth = self.credentials_tag(self.record, keys)
        return self.status(nodes, live)

    def execute_ha(self, record, keys):
        args = self.args
        members = record["members"]
        steps = record["steps"]
        def progress(stage, message):
            with self.lock:
                self.save(dict(phase="joining", haStage=stage, progress=message))

        def join(role):
            step = steps[role]
            target, key = step["target"], keys.pop(role)
            nodes = cluster_join.status(args)
            require(sorted([n["ip"], n["name"], n["uid"]] for n in nodes) == sorted(members))
            check_role(args, target)
            snapshot = (nodes, starter(args))
            with self.lock:
                self.ha_snapshot = snapshot
            # Fresh, role-specific tickets bind the actual voter UIDs. The
            # preliminary C check before B joined cannot authorize admission.
            report = {"networkPreview": True} if step["network"] else {}
            require(cluster_join.preview(args, target, key, report=report) == step["hostname"])
            network = step["network"]
            if network:
                network = dict(network, peers=sorted(n[2] for n in members))
                project_network.notice(network, target, report)
            node = self.join_one(dict(step, network=network), key)
            project_ha.check(not node.get("placementFailed"), "Mixed node joined. Database evolution did not start. Check REST and Functions endpoints.")
            require(node["name"] == step["hostname"] and node["ip"] == target["host"])
            members.append([node["ip"],node["name"],node["uid"]])
            return node

        try:
            result = project_ha.deploy([t["role"] for t in record["haPlan"]["targets"]], join,
                                       lambda: starter(args),
                                       lambda uid: cluster_join._guard(args,"entryDeploy",uid=uid), progress)
            updated = dict(self.record, phase="joined", node=result)
        except Exception as exc:
            print("Elastic HA stopped:",type(exc).__name__,flush=True)
            updated = dict(phase="failed", haStage=self.record["haStage"],
                           error=str(exc) if isinstance(exc,ssh.CheckFailure) else
                           "Deployment stopped. Check cluster membership and the project journal before retrying.")
        finally:
            keys.clear()
        with self.lock:
            self.save(updated)

    def join_one(self, record, key):
        args = self.args
        if record.get("network"):
            target = record["target"]
            cluster_join._check(args, target, record["hostname"])
            with ssh.connect(target, key, args.runtime) as run:
                require(ssh.preflight(run, worker=True, role=target.get("role", "worker")) == record["hostname"])
            project_network.apply(record["network"], cluster_join.status(args), target)
        result = cluster_join.join(args, record["target"], key, record["hostname"])
        # Admission survives a failed rollout. Both workflows need the node
        # identity, but neither may start database evolution on that result.
        if result.get("placementFailed"):
            return result
        role = record["target"].get("role")
        if role in ("mixed","standby") or (role=="witness" and record.get("upgradePair")):
            try:
                require(cluster_join._guard(args,"starterStart",uid=result["uid"]) is True)
            except (ValueError,KeyError,OSError) as exc:
                raise ssh.CheckFailure(UNCONFIRMED_START) from exc
        return result

    def execute(self, record, key):
        try:
            result = self.join_one(record, key)
            if result.pop("placementFailed", False):
                updated = dict(phase="failed", node=result, error="Server joined but application rollout failed. Check REST and Functions endpoints.")
            else:
                updated = dict(phase="joined", node=result)
        except Exception as exc:
            print("Join stopped:", type(exc).__name__, flush=True)
            updated = dict(phase="failed", error=str(exc) if isinstance(exc, ssh.CheckFailure) else "Join not confirmed. Check the cluster nodes before retrying.")
        with self.lock:
            self.save(updated)

    def confirm_witness(self, result):
        if self.record != dict(phase="failed", error=UNCONFIRMED_START):
            return
        starter = result["starter"]
        health = result.get("health", {})
        if not (result.get("control") and result.get("runtimeState") == "running"
                and starter.get("phase") == "protected" and starter.get("automatic")
                and starter.get("synchronous") and not health.get("blocked")
                and health.get("quorum") == "ready" and health.get("voters") == 3
                and health.get("controller") == "recorded" and health.get("sync") == health.get("expected") == 1
                and health.get("writer") == health.get("holder") == starter.get("primary")):
            return
        try:
            now = time.time()
            if not all(-2 <= now - health[k] <= 60 for k in ("at", "heartbeat")):
                return
            proof = cluster_join._guard(self.args, "confirmedWitness")
            if not (proof["operation"] == self.args.operation and proof["digest"] == self.args.digest
                    and proof["term"] == health["term"] and proof["controller"]):
                return
            nodes = {n["name"]: n for n in result["nodes"]}
            ordered = [nodes[starter[k]] for k in ("primary","standby","witness")]
            if len(nodes) != 3 or not all(n["ready"] for n in ordered) or proof["members"] != [
                    {k:n[k] for k in ("name","ip","uid")} for n in ordered]:
                return
        except (KeyError, TypeError, ValueError, OSError):
            return
        self.save(dict(phase="joined", node=ordered[-1], previous=self.record, confirmation=proof))
        result.pop("error", None)
        result["phase"] = "joined"

    def request(self, message):
        req = message.pop("request")
        require(message == self.binding)
        args = self.args
        with self.lock:
            if self.record["phase"] == "joining" and "haStage" in self.record:
                require(req == {"action":"status"})
                return self.status(*self.ha_snapshot)
        # The pinned guard validates the cluster, namespace, owner and Ready
        # control node itself. Do not also collect pod placement for this read.
        # Keep the original two guard calls for installer inspections.
        direct = req.get("action") == "configurationView" and "controlRelease" in req
        if direct:
            require(req == dict(action="configurationView", controlRelease=self.control["release"]))
        nodes = None if direct else cluster_join.status(args)
        action = req["action"]
        with self.lock:
            if self.record["phase"] == "planned":
                preview = self.record.get("plan") or self.record.get("haPlan")
                if preview and preview.get("expires", float("inf")) <= time.time():
                    self.save(dict(phase="idle"))
            if (not direct and self.record["phase"]=="failed" and self.record.get("stopped")
                    and not any(n["uid"]==self.record["node"]["uid"] for n in nodes)):
                self.save(dict(phase="drained",node=self.record["node"],progress="Worker removed."))
            if req == {"action":"status"}:
                result = self.status(nodes)
                if getattr(args, "guard_socket", None) and not result["busy"]:
                    try:
                        result["runtimeState"] = cluster_join._guard(args, "lifecycleStatus")
                    except (ValueError, OSError):
                        pass  # A legacy guard cannot authorize lifecycle changes.
                    try:
                        health = cluster_join._guard(args, "healthStatus")
                    except (ValueError,OSError):
                        health = None  # Legacy guards have no independent observations.
                    if isinstance(health,dict) and "at" in health:
                        if "control" in health:
                            project_control.match(health.pop("control"),self.control)
                            result["control"] = self.control
                        result["health"] = health
                        self.confirm_witness(result)
                return result
            require(self.record["phase"] not in ("joining","draining"))
            if direct or req == {"action":"configurationView"}:
                require(args.guard_socket and self.record["phase"] in ("idle","joined","drained")
                        and not self.record.get("stopped"))
                settings = cluster_join._guard(args, **req)
                if isinstance(settings,dict) and set(settings)=={"busy"} and settings["busy"] is True:
                    return dict(cluster=args.cluster,project=self.binding["id"],busy=True)
                return dict(cluster=args.cluster,project=self.binding["id"],settings=settings)
            if self.record.get("stopped"):
                require(action in ("drainFinish","scalingStatus"))
            if action in ("lifecyclePlan", "lifecycleApply"):
                require(self.record["phase"] in ("idle","joined","drained") and not self.record.get("stopped"))
                protocol = req.pop("controlProtocol",None)
                require(type(protocol) is int and protocol==self.control["protocol"] and
                        req.pop("controlRelease",self.control["release"])==self.control["release"])
                return dict(cluster=args.cluster, nodes=nodes, phase=self.record["phase"], control=self.control,
                            lifecycle=project_lifecycle.request(self, req))
            if action in ("drain","drainFingerprint","drainFinish"):
                return project_departure.start(self,nodes,req)
            if action=="forgetReleased":
                require(any(n.get("removable") and (n["name"],n["ip"],n["uid"]) ==
                            (req["node"],req["host"],req["uid"]) for n in nodes))
                require(cluster_join._guard(args, **req) is True)
                if self.record.get("node",{}).get("uid")==req["uid"]:
                    self.save(dict(phase="idle"))
                return self.status(cluster_join.status(args))
            if action in ("essStatus", "essPlan", "essApply"):
                return dict(cluster=args.cluster, nodes=nodes, ssh=True, phase=self.record["phase"],
                            ess=ess_request(args, req))
            if action in ("scalingStatus","scalingPlan","scalingApply"):
                return dict(cluster=args.cluster, nodes=nodes, ssh=True, phase=self.record["phase"],
                            **self.scaling.request(req))
            if action == "entryDeploy":
                require(self.record["phase"]!="planned" and set(req)=={"action","uid"} and isinstance(req["uid"],str)
                        and any(n["role"]=="witness" and n["ready"] and n["uid"]==req["uid"]
                                for n in nodes if n.get("role")))
                require(cluster_join._guard(args,**req) is True)
                return self.status(cluster_join.status(args))
            if action == "fingerprint":
                require(set(req)=={"action","host","port"})
                cluster_join._private(req["host"])
                ssh.destination(req["host"],req["port"],args.excluded)
                require(all(n["ip"] != req["host"] for n in nodes))
                try:
                    return dict(self.status(nodes),fingerprint=ssh.scan(req["host"],req["port"])[0])
                except (ValueError, OSError, subprocess.TimeoutExpired) as exc:
                    raise ssh.CheckFailure("Cannot read the SSH host key. Check the private address, port and Ed25519 support.") from exc
            try:
                release = aliyun_boot.release_digest()
            except (OSError, ImportError, ValueError) as exc:
                raise ssh.CheckFailure("The Manager host cannot verify its offline installer. Check the release files and project service permissions.") from exc
            binding = dict(self.binding, namespaceUID=args.namespace_uid, server=args.server,
                           digest=args.digest, release=release)
            if action in ("haPlan", "haApply"):
                return self.ha_request(req, nodes, binding)
            key = req.get("privateKey")
            if action == "plan":
                provider = req["provider"]
                record = dict(phase="planned",binding=binding)
                require(provider=="ssh")
                target = {k:req[k] for k in ("host","port","user","fingerprint")}
                if "role" in req:
                    target["role"] = req["role"]
                require(set(req)==set(target)|{"action","provider","privateKey"})
                check_role(args,target)
                try:
                    report = {"networkPreview": True} if project_network.configured() else {}
                    record.update(target=target, hostname=cluster_join.preview(args,target,key,report=report))
                    network = project_network.plan(nodes, target)
                    notice = project_network.notice(network, target, report)
                    if network:
                        record["network"] = network
                    if notice:
                        record["progress"] = notice
                except ssh.CheckFailure:
                    raise
                except subprocess.TimeoutExpired as exc:
                    raise ssh.CheckFailure("SSH preflight timed out. Check port access and the worker response time.") from exc
                except (ValueError, OSError) as exc:
                    raise ssh.CheckFailure("Worker preflight failed. Recheck SSH access, server requirements and the project connection.") from exc
                quote = dict(target, expires=int(time.time())+900, approval=secrets.token_hex(32))
                self.save(dict(record,plan=dict(quote,provider=provider)))
            else:
                record = self.record
                require(action=="apply" and record["phase"]=="planned" and binding==record["binding"] and "plan" in record)
                plan = record["plan"]
                require(time.time()<plan["expires"] and secrets.compare_digest(req["approval"],plan["approval"]))
                require(plan["provider"]=="ssh" and set(req)=={"action","approval","privateKey"} and key)
                check_role(args,record["target"])
                if record["target"].get("role")=="witness":
                    record = dict(record,upgradePair=any(n.get("role") in ("mixed","standby") for n in nodes))
                self.save(dict(record,phase="joining"))
                threading.Thread(target=self.execute,args=(record,key),daemon=True).start()
            return self.status(nodes)


class Handler(socketserver.StreamRequestHandler):
    timeout = 5
    def handle(self):
        try:
            line = self.rfile.readline(131073)
            require(line.endswith(b'\n') and len(line)<=131072)
            reply = self.server.console.request(json.loads(line))
        except Exception as exc:
            print("Project preflight stopped:", type(exc).__name__, flush=True)
            reply = dict(cluster=self.server.console.args.cluster)
            if isinstance(exc, ssh.CheckFailure):
                reply["error"] = str(exc)
        self.wfile.write(json.dumps(reply).encode()+b'\n')


def main():
    parser = argparse.ArgumentParser(allow_abbrev=False)
    for name in ("state","socket","bundle","guard-socket"):
        parser.add_argument("--"+name, type=Path, required=True)
    for name in ("cluster","namespace","namespace-uid","server","project","operation","digest"):
        parser.add_argument("--"+name,required=True)
    parser.add_argument("--gid",type=int,required=True)
    args = parser.parse_args()
    os.umask(0o077)
    args.excluded = {args.server}
    args.runtime = args.socket.parent
    private(args.state)
    require(args.runtime.resolve()==args.runtime and args.runtime.stat().st_uid==os.geteuid()
            and not args.runtime.stat().st_mode & 0o022)
    with (args.state/"worker.lock").open("a") as lock:
        fcntl.flock(lock,fcntl.LOCK_EX|fcntl.LOCK_NB)
        if args.socket.exists():
            require(stat.S_ISSOCK(args.socket.lstat().st_mode))
            args.socket.unlink()
        with socketserver.UnixStreamServer(str(args.socket),Handler) as server:
            server.console = Console(args)
            os.chown(args.socket,-1,args.gid)
            args.socket.chmod(0o660)
            server.serve_forever()


if __name__=="__main__":
    main()
