"""Attach SSH workers and explicitly trusted Starter HA servers."""
from argparse import Namespace
import ipaddress
import json
import os
from pathlib import Path
import re
import secrets
import subprocess
import socket
import tempfile
import time

import bundle
import compute_nodes
import worker_bundle
import worker_space
import release
import ssh_deploy as ssh
from ssh_deploy import require

GUARD = 'supabase-manager.io/join'
PROJECT = 'supabase-manager.io/project'
OWNER = 'supabase-manager.io/elastic-install'


ROLE = 'supabase-manager.io/starter-role'
TRUST = Path('/run/sbi-starter-trust.json' if os.getenv('SBI_STARTER_TRUST') == '/run/sbi-starter-trust.json' else '/etc/sbi/starter-join.json')
SERVER_TOKEN = Path('/var/lib/rancher/k3s/server/token')
STARTER_STATE = Path('/var/lib/sbi-starter-join')
SERVERS = ('witness', 'standby', 'mixed')


def _root_json(path):
    require(path.resolve() == path and path.is_file() and path.stat().st_uid == 0
            and path.stat().st_mode & 0o777 == 0o600 and path.stat().st_size <= 16384)
    return json.loads(path.read_bytes())


def _save_trust(name, record):
    with tempfile.NamedTemporaryFile(dir=STARTER_STATE,delete=False) as tmp:
        tmp.write(json.dumps(record).encode())
        tmp.flush()
        os.fsync(tmp.fileno())
    os.replace(tmp.name,STARTER_STATE/name)
    fd = os.open(STARTER_STATE,os.O_DIRECTORY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def _scope(args, config):
    return dict(cluster=args.cluster,operation=args.operation,project=args.project,
                namespaceUID=args.namespace_uid,server=args.server,digest=config["digest"])


def _validate_hosts(args, hosts):
    require(type(hosts) is list and len(hosts) <= 2)
    for host in hosts:
        require(set(host) == {'host','port','user','fingerprint','role'} and host['role'] in SERVERS
                and re.fullmatch(ssh.FINGERPRINT,host['fingerprint']) and host['user']=='root')
        _private(host['host'])
        ssh.destination(host['host'],host['port'],{args.server})
    require(len({h['host'] for h in hosts}) == len(hosts)
            and len({h['fingerprint'] for h in hosts}) == len(hosts)
            and len({h['role']=='witness' for h in hosts}) == len(hosts))


def starter_config(args):
    if not TRUST.exists():
        return {}
    config = _root_json(TRUST)
    require('registration' not in config,'unsigned Starter registration')
    require(config['cluster'] == args.cluster and config['operation'] == args.operation
            and re.fullmatch('[a-f0-9]{64}', config['digest']))
    if os.path.lexists(STARTER_STATE/"pair-trust.json"):
        import installer_trust
        config = installer_trust.load(args,config)
    if config.get("autoCIDRs"):
        require(type(config["autoCIDRs"]) is list and config["hosts"] == [])
        for raw in config["autoCIDRs"]:
            network = ipaddress.IPv4Network(raw)
            require(any(network.subnet_of(n) for n in compute_nodes.PRIVATE if n.version==4))
        path = STARTER_STATE/"hosts.json"
        if path.exists():
            saved = _root_json(path)
            require(saved["scope"] == _scope(args,config))
            config["hosts"] = saved["hosts"]
    _validate_hosts(args,config["hosts"])
    return config


def _authorized(args,config,target,digest):
    hosts = config.get("hosts",[])
    if "registration" in config:
        require(target==hosts[1] and target["role"]=="witness" and digest==config["digest"],
                "only the approved witness may join this existing pair")
        return
    if config.get("autoCIDRs") and digest == config["digest"]:
        _validate_hosts(args,hosts if target in hosts else hosts+[target])
        if any(ipaddress.IPv4Address(target["host"]) in ipaddress.IPv4Network(net)
               for net in config["autoCIDRs"]):
            return
    elif target in hosts and len(hosts)==2 and config["digest"] == digest:
        return
    raise ssh.CheckFailure("Starter server is not authorized for this project, role, SSH fingerprint or release.")


def starter_hosts(args):
    return starter_config(args).get('hosts', [])


def _topology(nodes, target):
    role = target['role']
    members = [n for n in nodes if n['control']]
    others = [n for n in members if n.get("role") in SERVERS]
    if (role not in SERVERS or len(members)!=1+len(others) or len(others)>1
            or not all(n["ready"] for n in members)
            or any((n["role"]=="witness")== (role=="witness") for n in others)):
        raise ssh.CheckFailure("Starter HA requires a Ready primary and at most one witness and one data server.")


def starter_request(args, req, nodes):
    import fcntl
    config = starter_config(args)
    require(req['action'] in ('starterPreview','starterJoin'))
    apply = req['action']=='starterJoin'
    pending = not apply and req.get("networkPreview") is True
    # A combined plan may check C before B exists. Never issue an admission
    # ticket for that probe, or permit its flag on starterJoin.
    future = not apply and req.get("futureWitness") is True
    require(not future or req["target"]["role"] == "witness")
    require(set(req)==({"futureWitness"} if future else set()) | ({"networkPreview"} if pending else set()) | {'action','target','key','digest'} | ({'hostname'} if apply else set()))
    target = req['target']
    _authorized(args,config,target,req["digest"])
    _topology(nodes,target)
    if not (SERVER_TOKEN.parent/'db/etcd/member/snap/db').is_file():
        raise ssh.CheckFailure('The existing K3s server must use embedded etcd.')
    STARTER_STATE.mkdir(mode=0o700,exist_ok=True)
    require(STARTER_STATE.resolve()==STARTER_STATE and STARTER_STATE.stat().st_uid==0
            and STARTER_STATE.stat().st_mode & 0o777 == 0o700)
    with (STARTER_STATE/'join.lock').open('a') as lock:
        fcntl.flock(lock,fcntl.LOCK_EX|fcntl.LOCK_NB)
        config = starter_config(args)
        _authorized(args,config,target,req["digest"])
        local = Namespace(**vars(args))
        local.state = local.runtime = STARTER_STATE
        local.bundle = Path(config['bundle'])
        local.digest = config['digest']
        call, live, identity = _cluster(local)
        _topology(live,target)
        migrated = "registration" in config
        if migrated:
            import installer_trust
            import checkpoint
            import project_starter
            require(not future and target["role"]=="witness")
            local.registration = config["registration"]
            installer_trust.ready(args,call,local.registration,checkpoint.snapshot(project_starter._state(args)))
        if (config.get("autoCIDRs") or migrated) and target["role"]=="witness" and not future:
            # The privileged socket must enforce the same order as Manager.
            import project_starter
            if not any(n.get("role") in ("mixed","standby") for n in live):
                raise ssh.CheckFailure("Add a data server before adding the witness.")
            status = project_starter.status(args,call,live)
            if not (status["available"] and status["phase"]=="awaiting-witness" and status["synchronous"]):
                raise ssh.CheckFailure("Wait for verified synchronous replication before adding the witness.")
        local.other_voters = []
        for node in live:
            if node["control"] and node["ip"] != args.server:
                require(any(h["role"]==node.get("role") and h["host"]==node["ip"] for h in config["hosts"]))
                local.other_voters.append(node["ip"])
        dynamic = bool(config.get("autoCIDRs")) or migrated
        if dynamic:
            binding = dict(scope=_scope(args,config),identity=list(identity),target=target,
                           voters=sorted(n["uid"] for n in live if n["control"]))
        if migrated:
            binding["registration"] = config["registration"]
        if not apply:
            report = {"networkPreview": True} if pending else {}
            name = preview(local,target,req['key'],report=report)
            if dynamic and not future:
                _save_trust("preview.json",dict(binding=binding,hostname=name,expires=time.time()+900))
            return dict(hostname=name,report=report)
        if dynamic:
            ticket = _root_json(STARTER_STATE/"preview.json")
            require(ticket["binding"]==binding and ticket["hostname"]==req["hostname"]
                    and time.time()<ticket["expires"],"HA preview changed or expired")
            (STARTER_STATE/"preview.json").unlink()
            if not migrated and target not in config["hosts"]:
                local.pending_trust = dict(scope=binding["scope"],hosts=config["hosts"]+[target])
        if target['role']=='mixed':
            import project_balance
            project_balance.preflight(local)
        worker = join(local,target,req['key'],req['hostname'])
        if target['role']=='mixed':
            try:
                return project_balance.apply(local,worker)
            except Exception:
                return dict(worker,placementFailed=True)
        return worker


def _starter_rpc(args, action, target, key, **extra):
    result = _guard(args, action, target=target, key=key, digest=args.digest, **extra)
    if result.get('error'):
        raise ssh.CheckFailure(result['error'])
    return result


def _server_pin(call, hostname, ip, uid=None):
    rows = [(n,o) for n,o in compute_nodes._inventory(call) if n['name']==hostname or n['ip']==ip]
    require(len(rows)==1)
    node, obj = rows[0]
    require(node['name']==hostname and node['ip']==ip and node['ready']
            and (uid is None or node['uid']==uid)
            and obj['metadata']['labels'].get('kubernetes.io/os')=='linux',
            'Expected a Ready embedded etcd member')
    return node,obj


def _server_token():
    value = SERVER_TOKEN.read_bytes()
    require(re.fullmatch(rb'K10[0-9a-f]{64}::server:[!-~]{1,4000}\n?',value),
            'Invalid K3s server credential')
    return value


def _private(address):
    ip = ipaddress.IPv4Address(address)
    require(str(ip) == address and any(ip in network for network in compute_nodes.PRIVATE),
            'Use a private IPv4 address')


def _guard(args, action, **params):
    with socket.socket(socket.AF_UNIX) as sock:
        sock.settimeout({"lifecycleDeploy":5400,"lifecycleCheck":180,"entryDeploy":280,"starterStart":3600,"starterJoin":5400,"starterPreview":240,"admit":720,"drainMove":720,"drainRollback":360,
                         "drainFinish":155}.get(action,75))
        sock.connect(str(args.guard_socket))
        sock.sendall(json.dumps(dict(action=action, **params)).encode()+b'\n')
        with sock.makefile("rb") as stream:
            return json.loads(stream.readline(256*1024))


def _cluster(args, *, batch_metadata=False):
    if getattr(args,"guard_socket",None):
        nodes, identity = _guard(args, "inventory")
        require(identity[0]==args.namespace_uid and identity[2]==args.operation)
        return None, nodes, tuple(identity)
    _private(args.server)
    require(re.fullmatch(ssh.NAME, args.project) and
            re.fullmatch('[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?', args.namespace))
    call = release.kubectl(str(args.kubeconfig), args.namespace)
    objects = None
    if batch_metadata:
        objects = release.get_named(call, args.namespace, (
            'namespace/kube-system', 'namespace/'+args.namespace, 'deployment/'+args.project+'-pg'))
    def meta(resource):
        obj = objects[resource] if objects is not None else json.loads(call('get', resource, '-o', 'json'))
        data = obj['metadata']
        require(data['uid'] and not data.get('deletionTimestamp'), 'Cluster object unavailable')
        return data
    require(meta('namespace/kube-system')['uid'] == args.cluster, 'Cluster identity changed')
    ns = meta('namespace/'+args.namespace)
    database = meta('deployment/'+args.project+'-pg')
    owner = database.get('annotations', {}).get(OWNER, '')
    require(database['namespace'] == args.namespace and re.fullmatch('[a-f0-9]{32}', owner)
            and (not getattr(args, 'namespace_uid', None) or ns['uid'] == args.namespace_uid)
            and (not getattr(args, 'operation', None) or owner == args.operation),
            'Project identity changed')
    inventory = compute_nodes._inventory(call)
    for n, obj in inventory:
        labels = obj['metadata']['labels']
        if labels.get(PROJECT)==owner:
            n["role"] = labels.get(ROLE, "worker")
        n["drainable"] = bool(n.get('role')=="worker" and n["ready"] and n["ip"] and not n["control"]
                              and n["ip"] != args.server and obj["metadata"]["labels"].get(PROJECT)==owner)
        n["removable"] = _orphan(n, obj, owner)
    nodes = sorted((n for n, _ in inventory), key=lambda n:n["name"])
    anchors = [n for n in nodes if n['ip'] == args.server]
    require(len(anchors) == 1 and anchors[0]['control'] and anchors[0]['ready'],
            'Expected a Ready cluster server')
    return call, nodes, (ns['uid'], database['uid'], owner, anchors[0]['uid'])


def _orphan(node, obj, owner):
    meta = obj["metadata"]
    return bool(meta["labels"].get(ROLE,"worker")=="worker" and node["ip"] and not node["ready"] and not node["control"]
                and not meta.get("deletionTimestamp") and meta["labels"].get(PROJECT) == owner
                and any(c["type"]=="Ready" and c["status"] in ("Unknown","False")
                        for c in obj["status"]["conditions"]))


def forget_released(call, args, req, *, expected=None):
    # Explicit operator confirmation of release. Never infer release from
    # a missed heartbeat, a filtered cloud list or a reused private address.
    import topology
    require(set(req)=={"action","node","host","uid"} and req["action"]=="forgetReleased")
    name = req["node"]
    _private(req["host"])
    require(req["host"] != args.server and req["uid"])
    node, obj = compute_nodes._pin(call,name,req["host"],req["uid"],released=True)
    require(obj and _orphan(node,obj,args.operation))
    require(expected is None or obj["metadata"]["resourceVersion"]==expected)
    compute_nodes._storage(call,obj)
    require(not topology._items(call,"pods","--all-namespaces","--field-selector","spec.nodeName="+name))
    for kind in ("deployments","statefulsets"):
        for item in topology._items(call,kind,"--all-namespaces"):
            pod = item["spec"]["template"]["spec"]
            require(name != pod.get("nodeName") and name not in json.dumps(pod.get("affinity",{}))
                    and name not in pod.get("nodeSelector",{}).values()
                    and name not in json.dumps(item["metadata"].get("annotations",{})))
    pins = {k:obj["metadata"][k] for k in ("uid","resourceVersion")}
    options = dict(apiVersion="v1",kind="DeleteOptions",preconditions=pins)
    call("delete","--raw","/api/v1/nodes/"+name,"-f","-",body=json.dumps(options).encode())
    return not any(n["uid"]==req["uid"] for n in compute_nodes.discover(call))


def status(args):
    _, nodes, _ = _cluster(args)
    return [dict(role=n.get('role',''), name=n['name'], uid=n['uid'], drainable=n.get('drainable',False), removable=n.get("removable",False), ip=n['ip'] or '', ready=n['ready'], control=n['control'],
                 schedulable=n['schedulable'] and n['ready'],
                 **({"workloads":n["workloads"]} if "workloads" in n else {})) for n in nodes]


def _check(args, target, hostname=None):
    require(target.get('role','worker') in ('worker',*SERVERS))
    _private(target['host'])
    ssh.destination(target['host'], target['port'], getattr(args,'excluded', ()))
    require(re.fullmatch('[a-z_][a-z0-9_-]{0,31}', target['user']) and
            re.fullmatch(ssh.FINGERPRINT, target['fingerprint']) and re.fullmatch('[0-9a-f]{64}', args.digest))
    _, nodes, identity = _cluster(args)
    if any(n['ip'] == target['host'] or n['name'] == hostname for n in nodes):
        raise ssh.CheckFailure('Host address or hostname already belongs to this cluster.')
    return identity


def prepare_worker(args,role="worker"):
    try:
        path, digest = worker_bundle.prepare(Path(args.bundle), args.digest, args.state/"worker-cache",role=role)
        db = 0
        if role in ("standby","mixed"):
            import elastic_pg
            directory = elastic_pg.ROOT / args.operation
            require(directory.resolve()==directory and (directory/'owner').read_text().strip()==args.operation)
            db = int(subprocess.check_output(['du','-sb',str(directory)],timeout=30).split()[0])
        prepared=Namespace(bundle=path, digest=digest, arch="amd64", worker=True, catalog=None,
                           role=role,measurement=worker_space.measure(path,database_bytes=db))
        if role in ("mixed","worker"):
            tags=bundle.check_workloads(path/"workloads.tar","amd64")
            if "haproxy:3.0" in tags or (role=="worker" and tags-worker_bundle.TAGS):
                prepared.catalog=bundle.manifest(prepared)["files"]["workloads.tar"]
        return prepared
    except (OSError, ValueError) as exc:
        raise ssh.CheckFailure("Cannot prepare the worker images. Check the Manager offline bundle and cache capacity.") from exc


def _check_network(run, args, target, report=None):
    # Report only validated addresses and fixed diagnostics, never SSH stderr.
    server, host = args.server, target["host"]
    _private(server)
    _private(host)
    try:
        route, = json.loads(run("ip -j -4 route get "+server))
        source = str(ipaddress.IPv4Address(route["prefsrc"]))
    except ssh.CheckFailure:
        raise
    except (ValueError, KeyError, TypeError, subprocess.TimeoutExpired) as exc:
        raise ssh.CheckFailure(f"Cannot determine the private route from {host} to {server}. Check the server network interface.") from exc
    if source != host:
        raise ssh.CheckFailure(f"Route to {server} uses {source} instead of {host}. Check the selected private IP and routing.")
    endpoints = [(server,6443,"K3s API")]
    if target.get("role","worker") != "worker":
        for voter in [server,*getattr(args,"other_voters",())]:
            _private(voter)
            endpoints.extend([(voter,2379,"etcd client"),(voter,2380,"etcd peer")])
    for address, port, service in endpoints:
        try:
            result = run(f'timeout 5 bash -c "exec 3<>/dev/tcp/{address}/{port}" || printf "%s" "$?"')
        except ssh.CheckFailure:
            raise
        except (ValueError,subprocess.TimeoutExpired) as exc:
            raise ssh.CheckFailure(f"SSH check interrupted from {host} to {address} TCP {port} ({service}). Retry the preview.") from exc
        if result:
            reason = "timed out" if result=="124" else "failed"
            message = f"{service} connection {reason} from {host} to {address} TCP {port}. Check private security groups, firewalls and listener."
            if result == "124" and report is not None and report.get("networkPreview"):
                report.setdefault("timeouts", []).append([address, port, message])
                continue
            raise ssh.CheckFailure(message)


def preview(args, target, key, *, prepared=None, report=None, future_witness=False):
    _check(args, target)
    role = target.get('role','worker')
    if role!='worker' and getattr(args,'guard_socket',None):
        options = {"networkPreview": True} if report and report.get("networkPreview") else {}
        if future_witness:
            options["futureWitness"] = True
        reply = _starter_rpc(args,'starterPreview',target,key,**options)
        if report is not None:
            report.update(reply['report'])
        return reply['hostname']
    with ssh.connect(target, key, args.runtime) as run:
        name = ssh.preflight(run, worker=True,role=role,report=report)
        prepared = prepared or prepare_worker(args,role)
        space = ssh.check_space(run, prepared.measurement)
        if report is not None:
            warnings = [v["warning"] for v in (report,space) if v.get("warning")]
            report.update(space)
            if warnings:
                report["warning"] = " ".join(warnings)
        _check_network(run,args,target,report)
    _check(args, target, name)
    return name


def _token(args):
    if getattr(args,"guard_socket",None):
        return _guard(args, "issue").encode()
    # Never pass the server token, even if agent-token links to it. The
    # K3s CLI creates an expiring Kubernetes bootstrap secret, with CA pin.
    result = subprocess.run(['k3s', 'token', 'create', '--ttl', '15m', '--kubeconfig', str(args.kubeconfig)],
                            stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, timeout=30)
    require(result.returncode == 0 and re.fullmatch(rb'K10[0-9a-f]{64}::[a-z0-9]{6}\.[a-z0-9]{16}\n?', result.stdout),
            'Unable to issue a short-lived K3s join credential')
    return result.stdout


def _admit(call, hostname, ip, guard, owner,role='worker'):
    require(role in ('worker',*SERVERS))
    isolated = role in ('witness','standby')
    pin = compute_nodes._pin if role=='worker' else _server_pin
    # Cloud and node controllers can lag the kubelet's Ready transition.
    # Never remove their taints, or follow a replacement node while waiting.
    uid = None
    deadline = time.monotonic()+45
    expected = dict(key=GUARD, value=guard, effect='NoSchedule')
    while True:
        node, obj = pin(call, hostname, ip, uid)
        uid = node['uid']
        meta, taints = obj['metadata'], obj['spec'].get('taints', [])
        require(uid and not node['cordoned'] and meta['labels'].get('kubernetes.io/hostname') == hostname
                and ROLE not in meta['labels'] and PROJECT not in meta['labels'] and taints.count(expected) == 1,
                'Worker registration guard missing or unexpected taints')
        # The server controller attaches etcd labels asynchronously after kubelet registration.
        if len(taints) == 1 and (role=='worker' or 'node-role.kubernetes.io/etcd' in meta['labels']):
            break
        require(time.monotonic() < deadline and all(t == expected or t['key'] in (
            'node.cloudprovider.kubernetes.io/uninitialized', 'node.kubernetes.io/not-ready')
            for t in taints), 'Unexpected or persistent worker taints')
        time.sleep(1)
    patch = [dict(op='test',path='/metadata/'+key,value=meta[key]) for key in ('uid','resourceVersion')]
    patch.extend([dict(op='test',path='/spec/taints',value=taints),
                  dict(op='add',path='/metadata/labels/supabase-manager.io~1project',value=owner),
                  dict(op='add',path='/metadata/labels/supabase-manager.io~1starter-role',value=role)])
    if isolated:
        patch.append(dict(op='replace',path='/spec/taints/0',value=dict(key=ROLE,value=role,effect='NoSchedule')))
    else:
        patch.append(dict(op='remove',path='/spec/taints/0'))
    call('patch','node/'+hostname,'--type=json','-p',json.dumps(patch,separators=(',',':')))
    ready, latest = pin(call, hostname, ip, node['uid'])
    require((role=='worker' or 'node-role.kubernetes.io/etcd' in latest['metadata']['labels'])
            and (patch[-1]['value'] in latest['spec'].get('taints',[]) if isolated else ready['schedulable'])
            and latest['metadata']['labels'].get(ROLE)==role and latest['metadata']['labels'].get(PROJECT) == owner,
            'Worker not schedulable or ownership changed')
    return dict(name=hostname, uid=node['uid'], ip=ip)


def join(args, target, key, hostname):
    identity = _check(args, target, hostname)
    role = target.get('role','worker')
    if role!='worker' and getattr(args,'guard_socket',None):
        return _starter_rpc(args,'starterJoin',target,key,hostname=hostname)
    if role!='worker':
        # Refuse unguarded calls even when the process happens to be privileged.
        require(getattr(args,'state',None)==STARTER_STATE and
                (target in starter_hosts(args) or target in getattr(args,"pending_trust",{}).get("hosts",[])))
    mode = {'worker':'join-agent','mixed':'join-server --starter --mixed','standby':'join-server --starter',
            'witness':'join-server --starter --witness'}[role]
    prepared = prepare_worker(args,role)
    require(preview(args, target, key, prepared=prepared) == hostname, 'Host identity changed')
    guard = secrets.token_hex(16)
    with ssh.connect(target, key, args.runtime) as run:
        with tempfile.TemporaryDirectory(dir=args.state) as tmp:
            prepared.state = Path(tmp)
            checksum = ssh.stage(prepared, run, hostname)
        require(_check(args, target, hostname) == identity, 'Project replaced during transfer')
        if role!="worker" and hasattr(args,"pending_trust"):
            # Persist only after verifying the pinned SSH session and staging successfully.
            fresh = starter_config(args)
            _authorized(args,fresh,target,args.digest)
            require(args.pending_trust==dict(scope=_scope(args,fresh),hosts=fresh["hosts"]+[target]))
            _save_trust("hosts.json",args.pending_trust)
        if role!="worker":
            require(target in starter_hosts(args))
            if hasattr(args,"registration") or os.path.lexists(STARTER_STATE/"pair-trust.json"):
                fresh = starter_config(args)
                require(fresh["registration"]==args.registration and target==fresh["hosts"][1])
                import installer_trust
                import checkpoint
                import project_starter
                call, _, current = _cluster(args)
                require(current==identity)
                installer_trust.ready(args,call,args.registration,checkpoint.snapshot(project_starter._state(args)))
        run(f"""
exec 9>/run/sbi-install.lock
flock -n 9
cd /opt/sbi
test "$(cat .ssh-release)" = {checksum}
test "$(hostname | tr A-Z a-z)" = {hostname}
token=$(mktemp /run/sbi-join.XXXXXXXX)
trap 'rm -f "$token"' EXIT
cat > "$token"
bash scripts/k3s/bootstrap.sh {mode} --bundle /opt/sbi/offline --digest {prepared.digest} --cleanup-worker --parent-digest {args.digest} \
  --server https://{args.server}:6443 --token-file "$token" --join-guard {guard} >/dev/null
""", data=_token(args) if role=="worker" else _server_token(), timeout=1200)
        if prepared.catalog:
            require(role in ("mixed","worker") and bundle.DIGEST.fullmatch(prepared.catalog))
            run("python3 -IB /opt/sbi/scripts/k3s/runtime_catalog.py --workloads-sha256 "+prepared.catalog,timeout=300)
        if role=='mixed':
            import starter_controller
            call, _, current = _cluster(args)
            require(current == identity, 'Project replaced during join')
            binding=starter_controller.stage_peer(call,run,args,hostname)
            _save_trust("controller-"+args.operation+".json",binding)
    call, _, current = _cluster(args)
    require(current == identity, 'Project replaced during join')
    if getattr(args,"guard_socket",None):
        return _guard(args,"admit",name=hostname,ip=target["host"],guard=guard,identity=identity)
    return _admit(call, hostname, target['host'], guard, identity[2],role)
