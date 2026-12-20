"""Coordinate one project worker withdrawal. Credentials only live on the worker thread."""
import threading
import time

import cluster_join as join
import project_retire as remote
import ssh_deploy as ssh
from ssh_deploy import require


def same(node, worker):
    return all(node.get(k) == worker[k] for k in ("name","uid","ip"))


def start(console, nodes, req):
    worker = dict(name=req["node"], uid=req["uid"], ip=req["host"])
    args = console.args
    join._private(worker["ip"])
    require(worker["uid"] and worker["ip"] != args.server)
    matches = [n for n in nodes if n["ip"] == worker["ip"] or n["name"] == worker["name"]]
    require(len(matches)==1 and same(matches[0],worker) and not matches[0]["control"])
    common = {"action","node","host","uid"}
    if req["action"]=="drainFinish":
        require(set(req)==common and console.record.get("stopped") and console.record["node"]==worker)
        target, key = None, None
    else:
        require(matches[0].get("drainable") and matches[0]["ready"])
        ssh.destination(worker["ip"],req["port"],args.excluded)
        if req["action"]=="drainFingerprint":
            require(set(req)==common|{"port"})
            return dict(console.status(nodes),fingerprint=ssh.scan(worker["ip"],req["port"])[0])
        require(req["action"]=="drain" and set(req)==common|{"user","port","privateKey","fingerprint"})
        target = {k:req[k] for k in ("host","port","user","fingerprint")}
        key = req["privateKey"]
        require(key)
    console.save(dict(phase="draining",node=worker,stopped=target is None,
                      progress="Checking worker identity and dependencies"))
    threading.Thread(target=execute,args=(console,worker,target,key),daemon=True).start()
    return console.status(nodes)


def execute(console, worker, target, key):
    args = console.args
    stopped = target is None

    def update(**fields):
        with console.lock:
            console.save(dict(phase="draining",node=worker,stopped=stopped,**fields))

    def guarded(action):
        require(join._guard(args,action,worker=worker) is True)

    def pinned(ready=False):
        return any(same(n,worker) and not n["control"] and (not ready or n.get("drainable"))
                   for n in join.status(args))

    error = "Check worker ownership, storage, workloads and available capacity."
    try:
        if not stopped:
            guarded("drainCheck")
            error = "Worker SSH or installation identity could not be verified."
            require(remote.preflight(args,target,key,worker))
            update(progress="Moving REST and Functions, checking endpoints and draining the worker")
            error = "Migration did not complete. Check placement and remaining capacity before retrying."
            guarded("drainMove")
            require(pinned(True))
            update(progress="Disabling the drained K3s agent")
            try:
                require(remote.stop(args,target,key,worker))
            except Exception:
                error = "Agent recovery unconfirmed. Check the worker and scheduling before retrying."
                require(pinned())
                require(remote.resume(args,target,key,worker))
                deadline = time.monotonic()+90
                while not pinned(True):
                    require(time.monotonic()<deadline)
                    time.sleep(3)
                guarded("drainRollback")
                error = "Could not stop the agent. Application placement was restored."
                raise
            stopped = True
        # After this point a lost acknowledgement can mean the Node is gone.
        # Never resume the worker or re-submit against another UID.
        error = "Agent stopped. Retry removal after checking the cluster."
        update(progress="Waiting for the agent to go offline and removing its cluster record")
        try:
            guarded("drainFinish")
        except Exception:
            require(not any(n["uid"]==worker["uid"] for n in join.status(args)))
        result = dict(phase="drained",node=worker,progress="Worker removed. The server has been retained.")
    except Exception as exc:
        print("Worker withdrawal stopped:",type(exc).__name__,flush=True)
        result = dict(phase="failed",node=worker,stopped=stopped,error=error)
    with console.lock:
        console.save(result)
