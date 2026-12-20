"""One local project per socket. No arbitrary kubectl or cloud command forwarding."""
import argparse
import fcntl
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
import project_departure
import project_network
import cluster_join
import ssh_deploy as ssh
from ssh_deploy import require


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
        raise ssh.CheckFailure("Cluster placement check failed. Check REST and Functions readiness, replica limits and database connection capacity.") from exc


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
        self.binding = dict(cluster=args.cluster, namespace=args.namespace, project=args.project,
                            id="ha.k3s-"+args.operation)
        self.path = args.state/"join.json"
        self.scaling = project_scaling.Controller(self)
        self.record = read(self.path) if self.path.exists() else dict(phase="idle")
        if self.record["phase"] == "planned" and self.record["plan"]["provider"] != "ssh":
            self.save(dict(phase="idle"))
        if self.record["phase"] == "draining":
            self.save(dict(self.record,phase="failed",progress="",error="Withdrawal interrupted. Refresh and retry this worker."))
        if self.record["phase"] == "joining":
            self.save(dict(phase="failed", error="Join interrupted. Check the cluster nodes before retrying."))

    def save(self, record):
        auto.save(self.path, record)
        self.record = record

    def status(self, nodes):
        phase = self.record["phase"]
        result = dict(cluster=self.args.cluster, nodes=nodes, busy=phase in ("joining","draining"),
                      ssh=True, aliyun=False, phase=phase)
        result["starter"] = starter(self.args)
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
            result["plan"] = self.record["plan"]
            result["progress"] = self.record.get("progress","")
        if phase == "failed":
            result["error"] = self.record["error"]
        return result

    def execute(self, record, key):
        args = self.args
        try:
            if record.get("network"):
                target = record["target"]
                cluster_join._check(args, target, record["hostname"])
                with ssh.connect(target, key, args.runtime) as run:
                    require(ssh.preflight(run, worker=True, role=target.get("role", "worker")) == record["hostname"])
                project_network.apply(record["network"], cluster_join.status(args), target)
            result = cluster_join.join(args, record["target"], key, record["hostname"])
            role = record["target"].get("role")
            if role in ("mixed","standby") or (role=="witness" and record.get("upgradePair")):
                try:
                    require(cluster_join._guard(args,"starterStart",uid=result["uid"]) is True)
                except (ValueError,KeyError,OSError) as exc:
                    raise ssh.CheckFailure("Server joined. HA evolution or controller startup was not confirmed. Check the project journal before retrying.") from exc
            if result.pop("placementFailed", False):
                updated = dict(phase="failed", node=result, error="Worker joined but application rollout failed. Check service endpoints.")
            else:
                updated = dict(phase="joined", node=result)
        except Exception as exc:
            print("Join stopped:", type(exc).__name__, flush=True)
            updated = dict(phase="failed", error=str(exc) if isinstance(exc, ssh.CheckFailure) else "Join not confirmed. Check the cluster nodes before retrying.")
        with self.lock:
            self.save(updated)

    def request(self, message):
        req = message.pop("request")
        require(message == self.binding)
        args = self.args
        nodes = cluster_join.status(args)
        action = req["action"]
        with self.lock:
            if (self.record["phase"]=="failed" and self.record.get("stopped")
                    and not any(n["uid"]==self.record["node"]["uid"] for n in nodes)):
                self.save(dict(phase="drained",node=self.record["node"],progress="Worker removed."))
            if req == {"action":"status"}:
                return self.status(nodes)
            require(self.record["phase"] not in ("joining","draining"))
            if self.record.get("stopped"):
                require(action in ("drainFinish","scalingStatus"))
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
                require(action=="apply" and record["phase"]=="planned" and binding==record["binding"])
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
            line = self.rfile.readline(65537)
            require(line.endswith(b'\n') and len(line)<=65536)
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
