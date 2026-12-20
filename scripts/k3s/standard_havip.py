"""One project-bound, externally reserved private VIP, advertised over unicast VRRP."""
from datetime import datetime, timezone
import hashlib
import ipaddress
import json

from standard_entry import ENTRY, OWNER, _matches, dns, fetch, require
import standard_vip

IMAGE = "docker.io/sbi/standard-havip:v1"


def layout(record, vip):
    _, ns, op, nodes = standard_vip.layout(record, vip)
    require(record["evolution"]["phase"] == "complete")
    require(all(len({n[key] for n in nodes}) == 3 and all(n[key] for n in nodes)
                for key in ("name", "ip", "uid")) and all(dns(n["name"]) for n in nodes))
    for value in [vip] + [n["ip"] for n in nodes]:
        ip = ipaddress.IPv4Address(value)
        require(str(ip) == value and ip.is_private and value.startswith(("10.", "172.", "192.168.")))
    return record["name"]+"-havip", ns, op, nodes


def _inspect(call, record, vip):
    name, ns, op, nodes = layout(record, vip)
    from standard_havip_service import exclusive, services
    exclusive(call, record, True)
    health, svc = services(call, record, vip)
    check = str(ipaddress.IPv4Address(health["spec"]["clusterIP"])) if health else None
    return name, ns, op, nodes, svc, check


def _agent(name, ns, op, nodes, slot, node, vip, check):
    peers = [n["ip"] for n in nodes if n != node]
    labels = {ENTRY+"-havip": op, ENTRY+"-havip-slot": slot}
    vrid = 1 + int(hashlib.sha256((op+vip).encode()).hexdigest(), 16) % 254
    values = dict(NODE_IP=node["ip"], PEER1=peers[0], PEER2=peers[1], VIP=vip,
                  VRID=str(vrid), PRIORITY=dict(a="120", b="100", c="150")[slot], LOCAL_CHECK=check)
    container = dict(name="havip", image=IMAGE, imagePullPolicy="Never", command=["/usr/local/bin/run"],
        env=[dict(name=k, value=v) for k, v in values.items()],
        resources=dict(requests=dict(cpu="10m", memory="12Mi"), limits=dict(memory="48Mi")),
        # Keepalived calls setgroups before exec of its local health script.
        securityContext=dict(readOnlyRootFilesystem=True, allowPrivilegeEscalation=False, runAsUser=0,
                             capabilities=dict(drop=["ALL"], add=["NET_ADMIN", "NET_RAW", "SETGID"])),
        volumeMounts=[dict(name="runtime", mountPath="/run")],
        readinessProbe={"exec":dict(command=["/usr/local/bin/check", "holder"]),
                        "periodSeconds":2, "timeoutSeconds":2, "failureThreshold":1})
    pod = dict(nodeName=node["name"], hostNetwork=True, automountServiceAccountToken=False,
               enableServiceLinks=False, containers=[container],
               volumes=[dict(name="runtime", emptyDir=dict(medium="Memory", sizeLimit="1Mi"))],
               securityContext=dict(seccompProfile=dict(type="RuntimeDefault")))
    if slot == "c":
        pod["tolerations"] = [dict(key="supabase-manager.io/starter-role", operator="Equal",
                                   value="witness", effect="NoSchedule")]
    return dict(apiVersion="apps/v1", kind="Deployment",
        metadata=dict(name=name+"-"+slot, namespace=ns, labels={ENTRY:op}, annotations={OWNER:op}),
        spec=dict(replicas=1, strategy=dict(type="Recreate"), selector=dict(matchLabels=labels),
                  template=dict(metadata=dict(labels=labels), spec=pod)))


def _validate(old, obj):
    require(_matches(old, obj))
    pod = old["spec"]["template"]["spec"]
    require(not any(pod.get(k) for k in ("hostPID", "hostIPC", "initContainers")))
    c = pod["containers"][0]
    require(not any(c.get(k) for k in ("args", "envFrom", "lifecycle"))
            and not c["securityContext"].get("privileged"))


def deploy(call, record, vip, preview=False):
    name, ns, op, nodes, svc, check = _inspect(call, record, vip)
    require(preview or (svc and check))
    todo = []
    for slot, node in zip("abc", nodes):
        obj = _agent(name, ns, op, nodes, slot, node, vip, check)
        old = fetch(call, "deployment/"+name+"-"+slot, ns, op)
        if old:
            require(check)
            _validate(old, obj)
        else:
            todo.append(obj)
    if not preview:
        for obj in todo:
            call("create", "-f", "-", body=json.dumps(obj).encode())
    return dict(changed=bool(todo), address=vip)


def status(call, record, vip):
    name, ns, op, nodes, svc, check = _inspect(call, record, vip)
    result = dict(phase="absent", address=vip, holder="")
    if not svc:
        return result
    result["phase"] = "degraded"
    if not check:
        return result
    holders, fresh = [], False
    for slot, node in zip("abc", nodes):
        dep = fetch(call, "deployment/"+name+"-"+slot, ns, op)
        if not dep:
            return result
        _validate(dep, _agent(name, ns, op, nodes, slot, node, vip, check))
        state = dep.get("status", {})
        if state.get("observedGeneration") != dep["metadata"].get("generation") or state.get("replicas") != 1:
            return result
        if state.get("readyReplicas") == 1:
            holders.append(node["name"])
        created = dep["metadata"].get("creationTimestamp")
        if created:
            age = datetime.now(timezone.utc) - datetime.fromisoformat(created.replace("Z", "+00:00"))
            fresh |= 0 <= age.total_seconds() < 120
    if len(holders) == 1:
        result.update(phase="ready", holder=holders[0])
    elif not holders and fresh:
        result.update(phase="starting")
    return result
