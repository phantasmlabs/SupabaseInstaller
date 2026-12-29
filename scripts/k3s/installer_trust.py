"""Explicit pair-only admission for dedicated projects deployed without Starter trust."""
import hmac
import os
from pathlib import Path
import re
import time

import cluster_join as join
import starter_controller as pair
from installer_host import absent, decode, digest, encode, file_sha, need, publish, sha, trusted
import worker_ledger as ledger

NAME = "pair-trust.json"
DOMAIN = b"sbi/dedicated-starter/v1"


def binding(args,uid):
    return dict(cluster=args.cluster,name=args.project,namespace=args.namespace,operation=args.operation,uid=uid)


def pending(call,args,peer,uid):
    """An existing object must have an independently supplied UID and exact pending payload."""
    raw = call("get","secret/"+args.project+"-controller","--ignore-not-found","-o","json")
    if uid is None:
        need(not raw.strip(),"unexpected controller registration")
        return None
    obj = decode(raw)
    meta = obj["metadata"]
    need(uid and meta.get("resourceVersion") and meta["uid"]==uid and meta["name"]==args.project+"-controller" and
         meta["namespace"]==args.namespace and meta.get("annotations",{}).get(pair.KEY)==args.operation and
         not any(meta.get(k) for k in ("deletionTimestamp","ownerReferences","finalizers")) and
         obj["type"]=="Opaque" and not obj.get("immutable") and
         obj["data"]==pair._payload(dict(pending=peer)),"controller not pending for the registered peer")
    return meta["resourceVersion"]


def hosts(args,items,peer):
    join._validate_hosts(args,items)
    need(len(items)==2 and [i["role"] for i in items]==["mixed","witness"] and
         items[0]["host"]==peer["ip"] and all(type(i["port"]) is int for i in items),
         "expected registered mixed host followed by independent witness")


def signed(secret,record):
    return dict(record=record,mac=ledger.signature(secret,DOMAIN,record))


def read(args,config,path,files):
    data = decode(trusted(path,private=True).read_bytes())
    rec = data["record"]
    need(hmac.compare_digest(encode(data),encode(signed(ledger.key(files),rec))) and
         set(config)=={"cluster","operation","digest","bundle","hosts"} and config["hosts"]==[] and
         rec["scope"]==join._scope(args,config) and rec["original"]==digest(config) and
         rec["controller"]==binding(args,rec["controller"]["uid"]) and rec["controller"]["uid"],
         "unverified dedicated Starter registration")
    hosts(args,rec["hosts"],rec["peer"])
    return rec


def load(args,config):
    from worker_guard import Files
    path = join.STARTER_STATE/NAME
    need(join.TRUST==Path("/run/sbi-starter-trust.json") and
         absent(join.STARTER_STATE/"hosts.json") and
         absent(join.STARTER_STATE/("controller-"+args.operation+".json")),
         "foreign or competing Starter registration")
    rec = read(args,config,path,Files(args.operation))
    return dict(config,hosts=rec["hosts"],registration=rec)


def verify_transition(service,scope,activation,root,node,*,required=False):
    """A migrated pair may hand off only its approved peer, witness and controller."""
    if not service.layout.root:
        need(not required,"expected dedicated project trust")
        return
    path = service.layout.starter/NAME
    if not required and absent(path):
        return
    from worker_guard import Files
    args = service.args
    if required:
        need(absent(path.parent/"hosts.json") and
             absent(path.parent/("controller-"+args.operation+".json")),
             "competing Starter registration during topology handoff")
    cfg = decode(trusted(service.layout.root/"binding.json",private=True).read_bytes())
    files = Files(args.operation,kit=Path(scope["kit"]))
    rec = read(args,cfg,path,files)
    need(rec["worker"]==digest(scope) and rec["journal"]==scope["journal"] and
         rec["activation"]==digest(activation) and rec["grant"]==digest(files.access(rec["worker"])) and
         rec["head"]==ledger.active(files,scope)["head"] and
         rec["controller"]==root["pairedController"] and rec["hosts"][1]["host"]==node["ip"] and
         root["evolution"]["ha"]["identity"]["replicas"]==[rec["peer"]],
         "witness handoff differs from the approved pair registration")


def review_pair(root,peer):
    r = root["evolution"]["ha"]
    layout = r["identity"]
    need(layout["starterRole"]=="mixed" and layout["witness"] is None and
         layout["replicas"]==[peer] and "pairedController" not in root and
         not r.get("realtimePair") and not layout.get("readers"),"only the original mixed pair can migrate")
    return r


def ready(args,call,rec,root):
    import installer_standard as standard
    import project_health
    import compute_nodes
    import v3_recovery
    admission(args,rec)
    need(digest(root)==rec["journal"],"registered pair changed")
    r = review_pair(root,rec["peer"])
    standard.member_check(root,r,rec["target"],compute_nodes.discover(call))
    standard.health_check(project_health.sample(args,call,root),r["database"]["failover"]["anchor"]["name"])
    v3_recovery.verify_bound_writer(call,r)
    check_pending(args,call,rec)
    mixed = rec["hosts"][0]
    need(join.ssh.scan(mixed["host"],mixed["port"])[0]==mixed["fingerprint"],
         "mixed node SSH fingerprint changed")


def check_pending(args,call,rec):
    need(pending(call,args,rec["peer"]["name"],rec["controller"]["uid"])==rec["resourceVersion"],
         "pending controller changed after approval")


def primary(args):
    import installer_units as units
    import project_starter
    unit = project_starter._unit(args)
    path = Path("/etc/systemd/system/sbi-starter-ha@.service")
    text = trusted(path).read_text()
    expected = "/usr/bin/python3 -IB /opt/sbi/scripts/k3s/v3.py watch --state /var/lib/sbi/v3/%i --authorize-cluster ${SBI_JOIN_CLUSTER} --kubeconfig /etc/rancher/k3s/k3s.yaml"
    need(units.prop(unit,"LoadState")=="loaded" and units.prop(unit,"ActiveState")=="inactive"
         and not units.prop(unit,"DropInPaths") and units.prop(unit,"FragmentPath")==str(path)
         and units.prop(unit,"NeedDaemonReload")=="no"
         and [l for l in text.splitlines() if l.startswith("ExecStart=")]==["ExecStart="+expected]
         and [l for l in text.splitlines() if l.startswith("EnvironmentFile=")]==["EnvironmentFile=/etc/sbi/manager/join.env"]
         and units.parse_env(Path("/etc/sbi/manager/join.env"))["SBI_JOIN_CLUSTER"]==args.cluster,
         "primary controller unit or authorized cluster changed")
    return digest([file_sha(path),*[file_sha(trusted(Path("/opt/sbi/scripts/k3s")/n))
                                  for n in ("v3.py","starter_controller.py","starter_evolve.py")]])


def peer_probe(run,args,peer,uid):
    # All command operands are fixed or validated against the pinned project.
    need(re.fullmatch("[a-z][a-z0-9-]{0,47}",args.project) and
         re.fullmatch(r"[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?",peer["name"]) and all(re.fullmatch("[a-f0-9-]{36}",v) for v in (args.cluster,peer["uid"])),"invalid project or peer")
    unit = "sbi-starter-peer@"+args.project+".service"
    source = Path(__file__).with_name("sbi-starter-peer@.service")
    script = f"""
test "$(id -u)" = 0
test "$(hostname | tr A-Z a-z)" = {peer['name']}
if test -e /etc/sbi/manager || test -L /etc/sbi/manager; then
  test -d /etc/sbi/manager
  test "$(realpath /etc/sbi/manager)" = /etc/sbi/manager
  test "$(stat -c %u /etc/sbi/manager)" = 0
  test -z "$(find /etc/sbi/manager -maxdepth 0 -perm /022 -print)"
fi
cd /opt/sbi/scripts/k3s
test "$(sha256sum sbi-starter-peer@.service | cut -d' ' -f1)" = {file_sha(source)}
systemctl is-active --quiet k3s
test "$(k3s kubectl get namespace kube-system -o jsonpath='{{.metadata.uid}}')" = {args.cluster}
test "$(k3s kubectl get node {peer['name']} -o jsonpath='{{.metadata.uid}}')" = {peer['uid']}
sha256sum v3.py starter_controller.py starter_evolve.py sbi-starter-peer@.service | sha256sum | cut -d' ' -f1
f=/etc/sbi/manager/{args.project}-controller.json
u=/etc/systemd/system/sbi-starter-peer@.service
test -z "$(systemctl show {unit} -p DropInPaths --value)"
"""
    if uid is None:
        script += f"""
test ! -e "$f" && test ! -L "$f" || exit 1
if test -e "$u" || test -L "$u"; then
  test "$(stat -c %u:%a:%h "$u")" = 0:644:1
  test "$(realpath "$u")" = "$u"
  cmp -s "$u" sbi-starter-peer@.service
  test "$(systemctl show {unit} -p FragmentPath --value)" = "$u"
  test "$(systemctl show {unit} -p ActiveState --value)" = inactive
  test "$(systemctl show {unit} -p UnitFileState --value)" = disabled
  test "$(systemctl show {unit} -p NeedDaemonReload --value)" = no
  echo shared
else
  test "$(systemctl show {unit} -p LoadState --value)" = not-found
  echo new
fi
"""
    else:
        script += f"""
test "$(stat -c %u:%a:%h "$u")" = 0:644:1
test "$(realpath "$u")" = "$u"
test "$(stat -c %u:%a:%h "$f")" = 0:600:1
test "$(realpath "$f")" = "$f"
test "$(systemctl show {unit} -p FragmentPath --value)" = "$u"
cmp -s "$u" sbi-starter-peer@.service
systemctl is-enabled --quiet {unit}
systemctl is-active --quiet {unit}
test "$(systemctl show {unit} -p NeedDaemonReload --value)" = no
systemctl show {unit} -p InvocationID --value
cat "$f"
"""
    lines = run(script).splitlines()
    need(re.fullmatch("[0-9a-f]{64}",lines[0]),"missing peer controller digest")
    if uid is not None:
        need(len(lines)>=3 and re.fullmatch("[0-9a-f]{32}",lines[1]) and
             decode("\n".join(lines[2:]))==binding(args,uid),"peer service differs from approved controller")
        return dict(code=lines[0],instance=lines[1])
    need(len(lines)==2 and lines[1] in ("shared","new"),"unexpected peer response")
    return dict(code=lines[0],reuse=lines[1]=="shared")


def registered_primary(args,scope,rec,installed):
    if "fleetSHA256" in rec:
        import installer_fleet
        return installer_fleet.primary(args,scope,rec["fleetSHA256"],installed=installed)
    return primary(args)


def admission(args,rec):
    from worker_guard import Files
    files = Files(args.operation)
    scope = files.read_scope(rec["worker"])
    need(scope["journal"]==rec["journal"] and digest(files.access(rec["worker"]))==rec["grant"] and
         digest(files.confirmed(rec["worker"]))==rec["activation"] and
         ledger.active(files,scope)["head"]==rec["head"] and registered_primary(args,scope,rec,True)==rec["primary"],
         "Worker, primary controller or configuration changed since registration")
    need(absent(join.STARTER_STATE/("controller-"+args.operation+".json")),
         "competing peer registration")


def before_start(args,call,rec,root,peer,witness,uid):
    import starter_evolve
    admission(args,rec)
    need(digest(root)==rec["journal"] and witness and witness["uid"]==uid and
         witness["ip"]==rec["hosts"][1]["host"] and peer["role"]=="mixed" and
         all(peer[k]==rec["peer"][k] for k in ("name","ip","uid")),
         "project, peer or admitted witness changed")
    r = review_pair(root,rec["peer"])
    layout = dict(r["identity"],witness={k:witness[k] for k in ("name","ip","uid")})
    starter_evolve.guard(call,layout,args.operation)
    starter_evolve.live_witness(call,layout)
    check_pending(args,call,rec)


def register(host,files,cli,key):
    import installer_worker as worker
    import installer_upgrade
    import worker_guard as guard
    import worker_release
    import installer_units
    import contextlib
    profile = trusted(cli.pair_profile,private=True)
    need(profile.stat().st_size<=16384 and file_sha(profile)==cli.pair_sha256,"unapproved pair profile")
    raw = profile.read_bytes()
    need(sha(raw)==cli.pair_sha256,"pair profile changed")
    cfg = decode(raw)
    fleet = "fleetSHA256" in cfg
    if fleet:
        import installer_fleet
        need(re.fullmatch("[0-9a-f]{64}",cfg["fleetSHA256"]),"missing historical controller pin")
    need(set(cfg)==({"hosts","pendingUID","primarySHA256","peerSHA256","scope"} |
                    ({"fleetSHA256"} if fleet else set())) and
         all(re.fullmatch("[0-9a-f]{64}",cfg[k]) for k in ("primarySHA256","peerSHA256","scope")) and
         (cfg["pendingUID"] is None or re.fullmatch("[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}",cfg["pendingUID"])),
         "invalid controller or Worker pins")
    pin = cfg["scope"]
    with worker.release_lease(host),contextlib.ExitStack() as stack:
        worker.verify(files,host,cli.manifest)
        stack.callback(os.close,files.lock(True))
        scope,event,activation,service,_,current = worker_release.registered(host,files,cli.manifest,pin)
        layout = service.layout
        need(layout.root and service.control and not scope.get("witness") and
             not scope["baseRuntime"]["automatic"] and scope["journal"]==scope["baseRuntime"]["journal"],
             "verified dedicated pair and granted Worker required")
        args,call,root,r = stack.enter_context(guard.project(scope,exclusive=True))
        peer, = r["identity"]["replicas"]
        review_pair(root,peer)
        hosts(args,cfg["hosts"],peer)
        mixed,witness = cfg["hosts"]
        folder = trusted(layout.starter,directory=True,private=True)
        stack.enter_context(ledger.project_lock(folder))
        original = layout.root/"binding.json"
        config = decode(trusted(original,private=True).read_bytes())
        need(config["hosts"]==[] and "autoCIDRs" not in config and
             scope["inputs"][str(original)]==file_sha(original),"foreign Starter trust")
        rec = dict(scope=join._scope(args,config),original=digest(config),hosts=cfg["hosts"],peer=peer,
                   journal=scope["journal"],target={k:scope["target"][k] for k in ("identity","system")},
                   grant=digest(event),activation=digest(activation),head=current["head"],worker=pin,
                   primary=cfg["primarySHA256"])
        installed = fleet and cfg["pendingUID"] is not None
        if fleet:
            rec["fleetSHA256"] = cfg["fleetSHA256"]
            package = installer_fleet.payload(args,scope)
            need(digest(package)==cfg["peerSHA256"],"unexpected Fleet peer package")
        def probe(uid):
            if fleet:
                return installer_fleet.peer(run,args,peer,package,uid)
            return peer_probe(run,args,peer,uid)
        def recheck():
            host.release_check()
            installer_units.idle_guard(layout)
            guard.check_inputs(scope)
            need(not os.listdir(folder) and file_sha(profile)==cli.pair_sha256 and
                 registered_primary(args,scope,rec,installed)==rec["primary"] and service.describe()==activation["active"] and
                 files.read_scope(pin)==scope and files.access(pin)==event and files.confirmed(pin)==activation and
                 ledger.active(files,scope)==current and host.read()==host.journal,
                 "registration, controller code, approval or active Worker changed")
            need(guard.validate(scope,args)[1]==root,"pair changed during registration")
        recheck()
        uid = cfg["pendingUID"]
        rv = pending(call,args,peer["name"],uid)
        need(join.ssh.scan(witness["host"],witness["port"])[0]==witness["fingerprint"],
             "witness SSH fingerprint mismatch")
        with join.ssh.connect(mixed,key,Path("/run")) as run:
            observed = probe(uid)
            need(observed["code"]==cfg["peerSHA256"],"unexpected peer controller code")
            plan = dict(action="register-pair",registration=dict(rec),peer=observed,uid=uid,version=rv,
                        profile=cli.pair_sha256,manifest=cli.manifest)
            token = installer_upgrade.token(plan,int(time.time()),cli.approve)
            result = dict(project=args.project,hosts=cfg["hosts"],scope=pin,createPeer=uid is None,
                          pendingUID=uid,registered=False,automatic=False)
            if fleet:
                result["fleet"] = {k:cfg[k] for k in ("fleetSHA256","primarySHA256","peerSHA256")}
            if cli.approve is None:
                return dict(result,approval=token,expires=int(token[:10])+600)
            recheck()
            need(join.ssh.scan(witness["host"],witness["port"])[0]==witness["fingerprint"] and
                 probe(uid)==observed and pending(call,args,peer["name"],uid)==rv,
                 "controller changed before registration")
            if uid is None:
                if fleet:
                    need(installer_fleet.primary(args,scope,cfg["fleetSHA256"],install_pin=rec["primary"])==rec["primary"],
                         "Fleet controller target changed")
                    installed = True
                    recheck()
                    staged = installer_fleet.peer(run,args,peer,package,None,install=True,expected=observed["shared"])
                    need(staged==dict(code=cfg["peerSHA256"],staged=True) and
                         installer_fleet.peer(run,args,peer,package,None,staged=True)==staged,
                         "different staged Fleet peer")
                    recheck()
                    pending(call,args,peer["name"],None)
                    installer_upgrade.token(plan,int(time.time()),cli.approve)
                    controller = pair.stage_peer(call,run,args,peer["name"],dedicated=True)
                else:
                    controller = pair.stage_peer(call,run,args,peer["name"],reuse_template=observed["reuse"])
                uid = controller["uid"]
                need(controller==binding(args,uid),"wrong staged peer")
                rv = pending(call,args,peer["name"],uid)
                observed = probe(uid)
            need(observed["code"]==cfg["peerSHA256"] and probe(uid)==observed,
                 "peer changed during registration")
            rec.update(controller=binding(args,uid),resourceVersion=rv,remote=observed)
            recheck()
            check_pending(args,call,rec)
            installer_upgrade.token(plan,int(time.time()),cli.approve)
            path = folder/NAME
            publish(path,encode(signed(ledger.key(files),rec)))
            need(read(args,config,path,files)==rec,"registration verification failed")
            return dict(result,registered=True,pendingUID=uid,receipt=file_sha(path))
