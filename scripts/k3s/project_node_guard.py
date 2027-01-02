"""Socket-activated local K3s adapter. No caller-selected commands or paths."""
from argparse import Namespace
import json
import os
from pathlib import Path
import re
import sys
sys.path.insert(0,str(Path(__file__).resolve().parent))
import cluster_join as join
import project_balance
import project_drain
import project_scaling
import project_control


def confirmed_witness(args, call, nodes):
    """Prove the current admission from original SSH trust and the live controller."""
    import checkpoint
    import project_starter
    import runtime_topology
    import starter_evolve
    from ssh_deploy import require

    config = join.starter_config(args)
    saved = join._root_json(join.STARTER_STATE / "hosts.json")
    require(saved["scope"] == join._scope(args, config) and not config.get("registration"))
    hosts = saved["hosts"]
    join._validate_hosts(args, hosts)
    require([h["role"] for h in hosts] == ["mixed", "witness"])
    binding = join._root_json(join.STARTER_STATE / ("controller-" + args.operation + ".json"))
    with checkpoint.runtime_preview(project_starter._state(args)) as journal:
        root = journal.read()
        project_starter._bound(args, root)
        require(not checkpoint.unresolved(root) and root["pairedController"] == binding
                and binding == dict(cluster=args.cluster, operation=args.operation, name=args.project,
                                    namespace=args.namespace, uid=binding["uid"]) and binding["uid"])
        ha = root["evolution"]["ha"]
        layout = ha["identity"]
        require(root["evolution"]["phase"] == "complete" and layout["starterRole"] == "mixed"
                and ha["database"]["failover"]["generation"] == 0 and not ha.get("realtimePair"))
        peer, = layout["replicas"]
        pins = [layout["db"], peer, layout["witness"]]
        require([h["host"] for h in hosts] == [n["ip"] for n in pins[1:]])
        require(len(nodes) == 3 and all(n["ready"] for n in nodes)
                and sorted((n["name"], n["ip"], n["uid"], n.get("role") or "") for n in nodes) ==
                sorted((n["name"], n["ip"], n["uid"], role)
                       for n, role in zip(pins, ("", "mixed", "witness"))))
        lease = runtime_topology.Lease(call, journal, root)
        require(lease.armed and lease.pair and lease.pin["holder"].split("/")[0] == layout["db"]["name"])
        starter_evolve.guard(call, layout, args.operation)
        starter_evolve.live_witness(call, layout)
        lease.check()
        return dict(operation=args.operation, digest=config["digest"], members=[
                    {k:n[k] for k in ("name","ip","uid")} for n in pins],
                    controller=binding["uid"], term=lease.pin["election"])


def handle(args, req):
    if req.get("action") == "configurationView" and "controlRelease" in req:
        if req != dict(action="configurationView", controlRelease=project_control.local()["release"]):
            raise ValueError("Configuration release changed")
        req = dict(action="configurationView")
    if req == {"action":"configurationView"} and os.environ.get("SBI_STANDARD_VIEW"):
        import checkpoint
        import standard_config
        call, _, _ = join._cluster(args, batch_metadata=True)
        try:
            return standard_config.view(args,call,os.environ["SBI_STANDARD_VIEW"])
        except checkpoint.RuntimeBusy:
            return dict(busy=True)
    call, nodes, identity = join._cluster(args)
    if req == {"action":"confirmedWitness"}:
        return confirmed_witness(args, call, nodes)
    if req.get("action") in ("lifecycleStatus", "lifecycleCheck", "lifecycleDeploy"):
        import project_lifecycle
        import project_runtime
        if req["action"]=="lifecycleStatus":
            if req!={"action":"lifecycleStatus"}:
                raise ValueError("Invalid lifecycle status request")
        else:
            req = req.copy()
            project_control.match(req.pop("control",None),project_control.local())
        # A fenced mixed pair needs a live Realtime singleton during election
        # (v3_relocate.realtime). Do not disable its failover prerequisites.
        if req.get("operation") in ("stop", "delete") and any(n.get("role") == "witness" for n in nodes):
            raise ValueError("Automatic failover requires active applications")
        # A change of member or role invalidates the reviewed scope even when
        # the database UID and the Deployment revisions have not changed.
        members = sorted((n["name"], n["uid"], n.get("role",""), n["ready"]) for n in nodes)
        if req.get("operation") in project_runtime.ACTIONS:
            try:
                return project_runtime.handle(args,call,(*identity,members),req)
            except project_runtime.realtime_pair.IdleCapacityError as exc:
                if req["operation"]!="realtimeRepair" or exc.reason not in ("cpu","memory","sample"):
                    raise
                return dict(operation="realtimeRepair",idleCDCBlocked=exc.reason)
            except project_runtime.realtime_pair.MemberCapacityError as exc:
                if req["operation"]!="realtimePair" or exc.reason not in ("cpu","memory","sample"):
                    raise
                return dict(operation="realtimePair",pairBlocked=exc.reason)
        if req.get("operation") in ("stop","restart","delete"):
            import checkpoint
            import project_starter
            path = project_starter._state(args)
            with checkpoint.runtime_reader(path):
                root=checkpoint.snapshot(path)
                if root.get("evolution",{}).get("ha",{}).get("realtimePair"):
                    raise ValueError("Return Realtime to the registered singleton before lifecycle changes")
                project_scaling.stable_writer(args,call,root)
                return project_lifecycle.guard(args, call, (*identity, members), req)
        if req.get("operation") in ("update","appsRollback","services","rollback"):
            import checkpoint
            import project_services
            import project_starter
            path = project_starter._state(args)
            if not path.is_dir() or path.resolve() != path or not os.access(path,os.W_OK):
                raise ValueError("A writable, bound project journal is required")
            scope=(checkpoint.runtime_preview(path) if req["action"]=="lifecycleCheck" else
                   checkpoint.runtime_transaction(path))
            with scope as journal:
                root=journal.read()
                project_scaling.stable_writer(args,call,root)
                lease=project_services.runtime.Lease(call,journal,root)
                run=project_services.update_apps if req["operation"] in ("update","appsRollback") else project_services.guard
                try:
                    result=run(args,call,(*identity,members),req,journal,lease=lease)
                except project_services.ReleaseFailure as error:
                    if error.compensation=="verified":
                        lease.finish()
                    # No operation or approval field. Older Managers also reject this reply.
                    return dict(compensation=error.compensation)
                lease.finish()
                return result
        return project_lifecycle.guard(args, call, (*identity, members), req)
    if req == {"action":"healthStatus"}:
        import compute_reads
        import project_health
        call = compute_reads.inventory_client(call,args.namespace,args.project)
        return dict(project_health.observe(args,call),control=project_control.local())
    if req == {"action":"starterStatus"} or req.get("action")=="starterStart":
        import project_starter
        if req["action"]=="starterStatus":
            return project_starter.status(args,call,nodes)
        return project_starter.start(args,call,nodes,req)
    if req.get("action")=="entryDeploy":
        import envoy_release
        return envoy_release.deploy_entry(args,call,nodes,req)
    operations = {"drainCheck":project_drain.preflight, "drainMove":project_drain.drain,
                  "drainRollback":project_drain.rollback, "drainFinish":project_drain.finish}
    if req.get("action") in operations and set(req)=={"action","worker"}:
        worker = req["worker"]
        if set(worker)!={"name","ip","uid"} or not worker["uid"] or worker["ip"]==args.server:
            raise ValueError("Invalid worker identity")
        join._private(worker["ip"])
        return operations[req["action"]](args,worker)
    if req.get("action")=="forgetReleased":
        return join.forget_released(call,args,req)
    if req == {"action":"inventory"}:
        try:
            from v3_manager_snapshot import live_workloads
            observed = live_workloads(call, args)
            for node in nodes:
                node["workloads"] = list(observed.get(node["name"], {}).values())
        except (ImportError, OSError, RuntimeError, ValueError, KeyError, TimeoutError):
            # An unavailable observation must not overwrite a valid snapshot.
            print("Project workload inventory unavailable", file=sys.stderr)
        return nodes, identity
    if req == {"action":"placementCheck"}:
        return project_balance.preflight(args)
    if req == {"action":"placementMinimum"}:
        return project_balance.minimum(args)
    if req.get("action") in ("scalingCheck","scalingDeploy"):
        import checkpoint
        import project_starter
        path = project_starter._state(args)
        with checkpoint.runtime_reader(path):
            root = checkpoint.snapshot(path)
            writer = project_scaling.stable_writer(args,call,root)
            return project_scaling.guard(args,call,nodes,identity,req,writer=writer)
    if req.get('action') in ('starterJoin','starterPreview'):
        try:
            return join.starter_request(args,req,nodes)
        except join.ssh.CheckFailure as exc:
            return dict(error=str(exc))
    if req == {"action":"issue"}:
        return join._token(args).decode()
    if (req.get("action")=="admit" and tuple(req["identity"])==identity
            and re.fullmatch("[0-9a-f]{32}",req["guard"])):
        join._private(req["ip"])
        worker = join._admit(call,req["name"],req["ip"],req["guard"],identity[2])
        try:
            return project_balance.apply(args, worker)
        except Exception as exc:
            print("Placement failed:", type(exc).__name__,file=sys.stderr)
            return dict(worker, placementFailed=True)
    raise ValueError("Invalid project operation")


if __name__=="__main__":
    args = Namespace(kubeconfig="/etc/rancher/k3s/k3s.yaml", **{
        k:os.environ["SBI_JOIN_"+k.upper()] for k in
        ("cluster","namespace","namespace_uid","operation","project","server")})
    try:
        print(json.dumps(handle(args,json.loads(sys.stdin.buffer.readline(65537)))))
    except Exception as exc:
        print(type(exc).__name__,file=sys.stderr)
        sys.exit(1)
