"""Two-slot managed HTTPS gateway release. Keep the original Nginx Secrets untouched."""
import base64
import copy
import hashlib
import http.client
import ipaddress
import json
import re
import secrets
import socket
import ssl
import subprocess
import time

import capacity
import checkpoint
import cluster_join
import gateway_drain
import project_health
import project_lifecycle
import project_scaling
import project_starter
import runtime_catalog
import runtime_topology
import standard_entry as entry
import standard_envoy as envoy
import standard_gateway as gateway
import starter_evolve
import topology
import v3_evolve
import v3_recovery
from ssh_deploy import require

SLOTS=("b","a")
ORIGINAL="nginx"
STAMP="supabase-manager.io/envoy-release"


def path(args):
    return cluster_join.STARTER_STATE/("https-gateway-"+args.operation)


def digest(value):
    return hashlib.sha256(checkpoint._encode(value)).hexdigest()


def revision(data):
    # Existing managed Secret revision format is part of the rollback contract.
    return hashlib.sha256(json.dumps(data,sort_keys=True).encode()).hexdigest()


def data(values):
    return {k:base64.b64encode(v).decode() for k,v in values.items()}


def image_set(node):
    """The original rollback tag must still resolve to one local repository digest."""
    rows=[i["names"] for i in node["status"]["images"] if "docker.io/library/nginx:alpine" in i["names"]]
    require(len(rows)==1,"missing local Nginx rollback tag")
    pins={tag for tag in rows[0] if re.fullmatch("docker.io/library/nginx@sha256:[0-9a-f]{64}",tag)}
    require(len(pins)==1,"missing or ambiguous Nginx rollback digest")
    return pins.pop()


def check_image(status,kind,pin,original):
    ref=status["imageID"].removeprefix("docker-pullable://")
    if kind==ORIGINAL:
        require(ref in (original,original.removeprefix("docker.io/")),"Nginx rollback image changed")
    else:
        require(ref!=pin["config"] and runtime_catalog.matches_image(pin,envoy.IMAGE,status),
                "unconfirmed Envoy manifest")


def template(record,node,slot,secret,values,*,official,sidecar=None):
    labels={gateway.LABEL:record["operation"]+"-"+slot}
    pod=gateway.pod_spec(node,secret)
    if official:
        c,=pod["containers"]
        # The existing private bind, TLS mount and service account policy stay in place.
        c.update(image=envoy.IMAGE,imagePullPolicy="Never",
                 command=["/usr/local/bin/envoy","-c","/cfg/envoy.json","--concurrency","1",
                          "--disable-hot-restart","-l","off"])
        pod["securityContext"].update(runAsUser=101,runAsGroup=101)
    if sidecar:
        pod["containers"].append(sidecar)
    return dict(metadata=dict(labels=labels,annotations={gateway.REV:revision(values)}),spec=pod)


def patch(call,dep,wanted,*,dry=False):
    current=dep["spec"]
    reply=project_lifecycle._patch(call,dep,[
        dict(op="test",path="/spec",value=current),
        dict(op="replace",path="/spec/template",value=wanted)],dry=dry)
    m=reply["metadata"]
    require(m["uid"]==dep["metadata"]["uid"] and m["name"]==dep["metadata"]["name"]
            and m["namespace"]==dep["metadata"]["namespace"] and m["resourceVersion"]
            and not m.get("ownerReferences") and not m.get("deletionTimestamp")
            and m["annotations"][entry.OWNER]==dep["metadata"]["annotations"][entry.OWNER]
            and m["labels"]==dep["metadata"]["labels"]
            and reply["spec"]==dict(current,template=reply["spec"]["template"])
            and entry._matches(reply["spec"]["template"],wanted),"unexpected gateway admission")
    pod=reply["spec"]["template"]["spec"]
    app=pod["containers"][0]
    require(not any(pod.get(k) for k in ("initContainers","ephemeralContainers","hostNetwork","hostPID","hostIPC"))
            and not any(app.get(k) for k in ("env","envFrom","lifecycle","args"))
            and not app["securityContext"].get("privileged"),"gateway pod admission changed")
    return reply


class ProbeFailure(RuntimeError):
    """A confirmed rollout failed its liveness check. Identity errors never use this path."""


def probe(host,node,slot,chain,anon):
    ctx=ssl.create_default_context()
    ctx.load_verify_locations(cadata=chain.decode("ascii"))
    if hasattr(ssl,"VERIFY_X509_PARTIAL_CHAIN"):
        ctx.verify_flags |= ssl.VERIFY_X509_PARTIAL_CHAIN
    leaf=ssl.PEM_cert_to_DER_cert(chain.split(b"-----END CERTIFICATE-----",1)[0].decode()+
                                  "-----END CERTIFICATE-----")
    ip=ipaddress.IPv4Address(node["ip"])
    require(ip.is_private and not ip.is_link_local and not ip.is_loopback,"invalid gateway probe host")
    for route,code,key in (("/rest/v1/",401,None),("/realtime/v1/api/tenants",403,None),
                           ("/auth/v1/health",200,anon)):
        try:
            with socket.create_connection((str(ip),gateway.PORT),timeout=5) as stream, \
                    ctx.wrap_socket(stream,server_hostname=host) as conn:
                require(conn.getpeercert(binary_form=True)==leaf,"gateway certificate changed")
                fields=("apikey: "+key+"\r\n") if key else ""
                conn.sendall(("GET "+route+" HTTP/1.1\r\nHost: "+host+"\r\n"+fields+
                              "Connection: close\r\n\r\n").encode("ascii"))
                reply=http.client.HTTPResponse(conn)
                reply.begin()
                if reply.status!=code:
                    raise ProbeFailure("gateway routing probe failed")
                if key:
                    require(reply.getheader("X-Gate")==slot,"request reached the wrong gateway")
                    result=json.loads(reply.read(32769))
                    require(isinstance(result,dict) and result.get("version"),"missing Auth health response")
        except ssl.SSLError:
            raise ValueError("gateway TLS identity not confirmed") from None
        except (OSError,http.client.HTTPException):
            raise ProbeFailure("gateway endpoint unavailable") from None


def healthy_entry(call,root):
    for _ in range(15):
        if entry.status(call,root)["phase"]=="ready":
            return
        time.sleep(1)
    raise ProbeFailure("paired HAProxy health check failed")


def controller(call,args,root):
    """Bind every slot change to the current election, without stopping its heartbeat."""
    project_starter._bound(args,root)
    r=runtime_topology.active(root)
    layout=r["identity"]
    require(layout.get("starterRole")=="mixed" and layout.get("witness") and root.get("pairedController")
            and not checkpoint.unresolved(root) and not r.get("migration") and not root.get("migration")
            and v3_recovery.bind(root)==v3_recovery.bind(r),"protected mixed gateway required")
    starter_evolve.guard(call,layout,args.operation)
    starter_evolve.live_witness(call,layout)
    source=v3_recovery.source(call,r)
    v3_recovery.verify_bound_writer(call,source)
    require(v3_recovery.bind(source)==v3_recovery.bind(root)
            and subprocess.run(["systemctl","is-active","--quiet",project_starter._unit(args)],
                               timeout=5).returncode==0,"protected controller is not active")
    require(v3_evolve.source_binding(call,r)==root["singleBinding"],"gateway input identity changed")
    status={}
    live=checkpoint.snapshot(project_starter._state(args))
    require(runtime_topology.same_observation(root,live),"project changed during gateway preflight")
    member=project_health.controller(call,live,runtime_topology.active(live),status)
    require(status["controller"]=="recorded" and -5<=time.time()-status["heartbeat"]<=60
            and call("get","--raw=/readyz/etcd").strip()==b"ok","unconfirmed controller heartbeat")
    scope,heartbeat=runtime_topology.controller_scope(member)
    require(heartbeat==status["heartbeat"],"inconsistent gateway controller observation")
    pin=runtime_topology.term(r)
    require(pin["armed"],"automatic takeover not ready")
    return dict(writer=pin,holder=status["holder"],term=status["term"],scope=scope,controller=root["pairedController"],
                registration=v3_recovery.bind(r))


def inputs(args,call,root,receipt=None):
    """Use the exact same TLS, key translations, upstreams and cache as the managed gateways."""
    host,_,table,_=project_starter.entry_binding(args,root)
    cache=None
    if table:
        import standard_redis
        redis=standard_redis.deploy(call,root,preview=True)
        require(not redis["changed"],"cache release in progress")
        cache=dict(table=table,redis=redis)
    source=gateway.sources(call,root,host,cache)
    addresses=source["addresses"]
    files=source["values"]["a"]
    mapped=envoy.opaque_keys(files["opaque.conf"])
    pins=gateway_drain.entry_pins(call,root,host,receipt)
    for role in addresses:
        name=root["name"]+"-"+("sys-bgsgs" if role=="system-bgsgs" else role)
        obj=gateway.owned(call,root,"service",name)
        pins["service/"+name]=[obj["metadata"]["uid"],digest(obj["spec"])]
    sources={}
    for slot in SLOTS:
        name=root["name"]+"-gateway-"+slot
        secret=source["observed"][slot]
        m=secret["metadata"]
        require(m["uid"] and m["resourceVersion"] and not m.get("ownerReferences")
                and m["labels"]=={gateway.LABEL:root["operation"]+"-"+slot}
                and secret.get("type","Opaque")=="Opaque","foreign gateway source")
        expected=data(source["values"][slot])
        require(secret["data"]==expected,"changed gateway certificate, rules or credentials")
        pins["secret/"+name]=[m["uid"],m["resourceVersion"],revision(expected)]
        sources[slot]=expected
    return dict(host=host,keys=source["keys"],addresses=addresses,cache=cache,sidecar=source["sidecar"],
                mapped=mapped,sources=sources,pins=pins,chain=files["tls.crt"])


def candidate(values,settings):
    settings=envoy.budget(**settings)
    configs={}
    for slot in SLOTS:
        files=values["sources"][slot]
        config=envoy.configuration(values["host"],slot,values["keys"],values["addresses"],
                                   values["mapped"],values["cache"],settings=settings)
        configs[slot]={"envoy.json":base64.b64encode(config).decode(),"tls.crt":files["tls.crt"],
                       "tls.key":files["tls.key"]}
    doc,manifest=runtime_catalog.catalog()
    meta=dict(release=doc["selected"],catalog=manifest,settings=settings,image=envoy.IMAGE,
              configs={k:revision(obj) for k,obj in configs.items()})
    return digest(meta),meta,configs


def secret_name(root,slot,rev):
    return "sbi-envoy-"+root["operation"][:16]+"-"+slot+"-"+rev[:24]


def secret(root,slot,rev,values):
    m=dict(name=secret_name(root,slot,rev),namespace=root["namespace"],
           annotations={entry.OWNER:root["operation"],STAMP:rev})
    return dict(kind="Secret",apiVersion="v1",metadata=m,type="Opaque",immutable=True,data=values)


def validator(root,node,slot,rev):
    # No listener, host port, service account or controller. The real image
    # parses the actual immutable Secret with the same unprivileged filesystem.
    name=secret_name(root,slot,rev)
    spec=template(root,node,slot,name,{},official=True)["spec"]
    app,=spec["containers"]
    app["command"]+=["--mode","validate"]
    del app["ports"],app["readinessProbe"]
    spec.update(restartPolicy="Never",activeDeadlineSeconds=60)
    m=dict(name=name,namespace=root["namespace"],annotations={entry.OWNER:root["operation"],STAMP:rev})
    return dict(kind="Pod",apiVersion="v1",metadata=m,spec=spec)


def create(call,obj,*,dry):
    reply=json.loads(call("create","-f","-","-o","json",*(["--dry-run=server"] if dry else []),
                          body=checkpoint._encode(obj)))
    require(entry._matches(reply,obj) and not reply["metadata"].get("ownerReferences")
            and not reply["metadata"].get("deletionTimestamp"),"candidate admission conflict")
    if not dry:
        require(reply["metadata"]["uid"] and reply["metadata"]["resourceVersion"],"missing creation receipt")
    if obj["kind"]=="Pod":
        spec=reply["spec"]
        c,=spec["containers"]
        require(not any(spec.get(k) for k in ("initContainers","ephemeralContainers","hostNetwork","hostPID","hostIPC"))
                and not any(c.get(k) for k in ("ports","envFrom","env","args","lifecycle"))
                and not c["securityContext"].get("privileged"),"unsafe validator admission")
    else:
        require(reply["data"]==obj["data"],"candidate secret admission changed")
    return reply


def clean_validator(call,root,live):
    meta=live["metadata"]
    options=dict(kind="DeleteOptions",apiVersion="v1",preconditions=project_lifecycle._pins(meta))
    ref="/api/v1/namespaces/"+root["namespace"]+"/pods/"+meta["name"]
    call("delete","--raw",ref,"-f","-",body=checkpoint._encode(options))


def snapshot_dep(obj):
    m=obj["metadata"]
    return dict(uid=m["uid"],generation=m["generation"],spec=digest(obj["spec"]),
                annotations=digest({k:v for k,v in m["annotations"].items()
                                    if k!="deployment.kubernetes.io/revision"}))


def serving(state,slot):
    pending=state.get("pending")
    if pending and slot in pending["done"]:
        return pending["to"]
    return state["active"]


class Gateways:
    def __init__(self,args,call,root,previous):
        self.args,self.call,self.root=args,call,root
        self.election=controller(call,args,root)
        self.inputs=inputs(args,call,root,previous)
        layout=runtime_topology.active(root)["identity"]
        self.nodes={"a":layout["db"],"b":layout["replicas"][0]}
        self.images,self.fallback=self.offline()
        source=dict(inputs=self.inputs["pins"],nodes=self.nodes,fallback=self.fallback,host=self.inputs["host"])
        self.state=copy.deepcopy(previous) if previous else dict(operation=args.operation,identity=v3_recovery.bind(root),
            origin=source,active=ORIGINAL,phase="nginx",revisions={},slots={})
        state=self.state
        require(state["identity"]==v3_recovery.bind(root) and state["operation"]==args.operation
                and state["origin"]==source,"gateway rollback source changed")
        self.fronts=gateway_drain.Frontends(self)
        self.manifests={}
        self.live={}
        for slot in SLOTS:
            dep=self.dep(slot)
            if not previous:
                state["slots"][slot]=snapshot_dep(dep)
            self.verify_spec(slot,dep)
            self.live[slot]=dep

    def offline(self):
        nodes=topology._items(self.call,"nodes")
        evidence=runtime_catalog.evidence(nodes,[(n["name"],{envoy.IMAGE}) for n in self.nodes.values()])
        fallback={}
        for slot,pin in self.nodes.items():
            node,=[n for n in nodes if n["metadata"]["name"]==pin["name"]]
            require(node["metadata"]["uid"]==pin["uid"],"gateway host replaced")
            fallback[slot]=image_set(node)
        return evidence,fallback

    def check(self):
        live=checkpoint.snapshot(project_starter._state(self.args))
        require(runtime_topology.same_observation(self.root,live)
                and controller(self.call,self.args,live)==self.election,"gateway controller term changed")
        self.root=live
        require(inputs(self.args,self.call,live,self.state)==self.inputs and self.offline()==(self.images,self.fallback),
                "gateway inputs changed")

    def dep(self,slot):
        obj=gateway.owned(self.call,self.root,"deployment",self.root["name"]+"-gateway-"+slot)
        m=obj["metadata"]
        labels={gateway.LABEL:self.root["operation"]+"-"+slot}
        require(m["uid"] and m["resourceVersion"] and not m.get("ownerReferences") and m["labels"]==labels
                and obj["spec"]["replicas"]==1 and obj["spec"]["selector"]==dict(matchLabels=labels)
                and obj["spec"]["strategy"]=={"type":"Recreate"} and not obj["spec"].get("paused"),
                "gateway deployment ownership changed")
        return obj

    def pin(self,slot):
        return self.images["nodes"][self.nodes[slot]["name"]]["images"][envoy.IMAGE]

    def load(self,rev):
        if rev not in self.manifests:
            stored=self.state["revisions"][rev]["meta"]
            actual,meta,configs=candidate(self.inputs,stored["settings"])
            require(actual==rev and meta==stored,"gateway revision no longer reproducible")
            self.manifests[rev]=configs
        return self.manifests[rev]

    def verify_secret(self,slot,rev):
        expected=secret(self.root,slot,rev,self.load(rev)[slot])
        obj=gateway.owned(self.call,self.root,"secret",expected["metadata"]["name"])
        m=obj["metadata"]
        require(project_lifecycle._pins(m)==self.state["revisions"][rev]["secrets"][slot]
                and not m.get("ownerReferences") and entry._matches(obj,expected) and obj["data"]==expected["data"],
                "candidate secret changed")

    def desired(self,slot,rev):
        if rev==ORIGINAL:
            name=self.root["name"]+"-gateway-"+slot
            values=self.inputs["sources"][slot]
        else:
            name=secret_name(self.root,slot,rev)
            values=self.load(rev)[slot]
        return template(self.root,self.nodes[slot],slot,name,values,official=rev!=ORIGINAL,
                        sidecar=self.inputs["sidecar"])

    def verify_spec(self,slot,dep):
        rev=serving(self.state,slot)
        if rev!=ORIGINAL:
            self.verify_secret(slot,rev)
        require(snapshot_dep(dep)==self.state["slots"][slot],"gateway deployment revision changed")
        # A server dry run restores all Kubernetes defaults before comparing
        # the complete spec. Never adopt injected sidecars or edited mounts.
        wanted=patch(self.call,dep,self.desired(slot,rev),dry=True)
        require(wanted["spec"]==dep["spec"],"gateway template drift")

    def healthy(self,slot):
        dep=self.dep(slot)
        self.verify_spec(slot,dep)
        if not project_lifecycle._healthy(dep):
            raise ProbeFailure("gateway is not ready")
        key=gateway.LABEL+"="+self.root["operation"]+"-"+slot
        pods=topology._items(self.call,"pods","-l",key)
        require(len(pods)==1,"ambiguous gateway pod")
        pod,=pods
        rs=capacity._owner(pod,"ReplicaSet")
        replica,=[obj for obj in topology._items(self.call,"replicasets","-l",key)
                  if obj["metadata"]["uid"]==rs and not obj["metadata"].get("deletionTimestamp")]
        spec=pod["spec"]
        expected=dep["spec"]["template"]["spec"]
        require(capacity._owner(replica,"Deployment")==dep["metadata"]["uid"]
                and not pod["metadata"].get("deletionTimestamp") and topology._ready(pod)
                and pod["metadata"]["namespace"]==self.root["namespace"] and spec["nodeName"]==self.nodes[slot]["name"]
                and spec["containers"]==expected["containers"] and spec["volumes"]==expected["volumes"]
                and not spec["automountServiceAccountToken"] and not any(spec.get(k) for k in
                    ("initContainers","ephemeralContainers","hostNetwork","hostPID","hostIPC")),
                "foreign gateway pod")
        status,=[s for s in pod["status"]["containerStatuses"] if s["name"]=="gateway"]
        require(status["ready"] and status["containerID"] and "running" in status["state"],"gateway not serving")
        check_image(status,serving(self.state,slot),self.pin(slot),self.fallback[slot])
        probe(self.inputs["host"],self.nodes[slot],slot,self.inputs["chain"],self.inputs["keys"][0])
        return [pod["metadata"]["uid"],status["containerID"],status["restartCount"]]

    def validate(self,slot,rev,save):
        obj=validator(self.root,self.nodes[slot],slot,rev)
        state=self.state["revisions"][rev]
        validators=state.setdefault("validators",{})
        name=obj["metadata"]["name"]
        if slot not in validators:
            created=create(self.call,obj,dry=False)
            validators[slot]=created["metadata"]["uid"]
            save()
        for _ in range(65):
            finished=state["validated"].get(slot)==validators[slot]
            live=gateway.owned(self.call,self.root,"pod",name,optional=finished)
            if finished and live is None:
                # Deletion acknowledged by the API, local cleanup receipt interrupted.
                del validators[slot]
                save()
                return
            require(live["metadata"]["uid"]==validators[slot] and entry._matches(live,obj)
                    and not live["metadata"].get("ownerReferences"),"gateway validator replaced")
            phase=live["status"]["phase"]
            if phase in ("Succeeded","Failed"):
                break
            time.sleep(1)
        require(phase=="Succeeded","Envoy rejected the candidate or timed out")
        status,=live["status"]["containerStatuses"]
        require(status["state"]["terminated"]["exitCode"]==0 and status["restartCount"]==0,
                "Envoy validation did not complete")
        check_image(status,rev,self.pin(slot),self.fallback[slot])
        state["validated"][slot]=validators[slot]
        save()
        clean_validator(self.call,self.root,live)
        del validators[slot]
        save()


    def stage_plan(self,settings):
        rev,meta,files=candidate(self.inputs,settings)
        require(self.state.get("staging",rev)==rev,"finish the original stage first")
        record=self.state["revisions"].setdefault(rev,dict(meta=meta,secrets={},validated={}))
        require(record["meta"]==meta,"different candidate release")
        self.manifests[rev]=files
        for slot in SLOTS:
            if slot in record["secrets"]:
                self.verify_secret(slot,rev)
            else:
                create(self.call,secret(self.root,slot,rev,files[slot]),dry=True)
            if slot not in record["validated"] and slot not in record.get("validators",{}):
                create(self.call,validator(self.root,self.nodes[slot],slot,rev),dry=True)
            patch(self.call,self.live[slot],self.desired(slot,rev),dry=True)
        return rev

    def stage(self,rev,save):
        state=self.state
        state.update(staging=rev,phase="staged")
        save()
        record=state["revisions"][rev]
        for slot in SLOTS:
            self.check()
            if slot not in record["secrets"]:
                obj=secret(self.root,slot,rev,self.load(rev)[slot])
                result=create(self.call,obj,dry=False)
                record["secrets"][slot]=project_lifecycle._pins(result["metadata"])
                save()
            self.verify_secret(slot,rev)
            if slot not in record["validated"] or slot in record.get("validators",{}):
                self.validate(slot,rev,save)
            self.verify_secret(slot,rev)
        self.check()
        require(self.instances()==self.approved,"traffic changed during validation")
        del state["staging"]
        state["staged"]=rev
        save()

    def instances(self):
        live={slot:self.healthy(slot) for slot in SLOTS}
        healthy_entry(self.call,self.root)
        return live

    def review(self,target=None):
        state=self.state
        staged=state.get("staged")
        version=target or staged or state["active"]
        limits=envoy.budget() if version==ORIGINAL else state["revisions"][version]["meta"]["settings"]
        result=dict(phase=state["phase"],active=state["active"],
                    totalSeconds=limits["total"],idleSeconds=limits["idle"])
        if staged:
            result["candidate"]=staged
        return result

    def plan(self,action,req):
        state=self.state
        pending=state.get("pending")
        require(not pending or action in ("inspect","rollback"),"interrupted switch needs rollback")
        require(not state.get("staging") or action in ("inspect","stage","configure"),
                "incomplete gateway stage")
        target=None
        self.approved={}
        if not pending:
            self.approved=self.instances()
        else:
            require(not pending.get("sending"),"unacknowledged gateway change")
            require(pending["from"]==state["active"] and len(set(pending["done"]))==len(pending["done"])
                    and set(pending["done"])<=set(SLOTS),"invalid switch journal")
            hold=pending.get("drain")
            if hold:
                slot=hold["slot"]
                require(slot in SLOTS and len(set(hold["disabled"]))==len(hold["disabled"])
                        and set(hold["disabled"])<=set(gateway_drain.FRONTS),"invalid gateway drain")
            for slot in SLOTS:
                if slot not in pending["done"] or not hold or hold["slot"]!=slot or not hold.get("empty"):
                    self.approved[slot]=self.healthy(slot)
            if not hold:
                healthy_entry(self.call,self.root)
        if action=="inspect":
            return None,0
        if action in ("stage","configure"):
            settings=(envoy.budget(req["envoyTotal"],req["envoyIdle"]) if action=="configure" else envoy.budget())
            target=self.stage_plan(settings)
            return target,int(target not in (state.get("staged"),state["active"]) or bool(state.get("staging")))
        if action=="switch":
            target=state.get("staged")
        elif action=="rollback":
            target=pending["from"] if pending else state.get("previous")
        else:
            require(action=="restore","unknown gateway action")
            target=ORIGINAL
        require(target and (pending or target!=state["active"]),"no compatible gateway revision")
        self.fronts.prepare()
        self.wanted={}
        for slot in SLOTS:
            if target!=ORIGINAL:
                record=state["revisions"][target]
                require(set(record["validated"])==set(SLOTS) and not record.get("validators"),
                        "gateway validation is not complete")
                self.verify_secret(slot,target)
            self.wanted[slot]=patch(self.call,self.live[slot],self.desired(slot,target),dry=True)["spec"]
        return target,1

    def replace(self,slot,target,save,*,undo):
        self.check()
        other="a" if slot=="b" else "b"
        require(self.healthy(other)==self.approved[other],"other gateway restarted or changed")
        state=self.state
        pending=state["pending"]
        require(not pending.get("sending"),"unacknowledged gateway write")
        if not self.fronts.drain(slot,save):
            raise ProbeFailure("active gateway connections did not drain")
        self.check()
        require(self.healthy(other)==self.approved[other],"other gateway changed during drain")
        if not undo:
            require(self.healthy(slot)==self.approved[slot],"gateway restarted since preview")
        current=self.dep(slot)
        self.verify_spec(slot,current)
        if target!=ORIGINAL:
            self.verify_secret(slot,target)
        wanted=self.desired(slot,target)
        dry=patch(self.call,current,wanted,dry=True)
        if not undo:
            require(dry["spec"]==self.wanted[slot],"admission changed since preview")
        else:
            require(digest(dry["spec"])==pending["before"][slot]["spec"],"rollback spec changed")
        pending["sending"]=dict(slot=slot,uid=current["metadata"]["uid"],
                                version=current["metadata"]["resourceVersion"],target=digest(dry["spec"]))
        save()
        updated=patch(self.call,current,wanted)
        require(updated["spec"]==dry["spec"] and
                updated["metadata"]["resourceVersion"]!=current["metadata"]["resourceVersion"] and
                updated["metadata"]["generation"]==current["metadata"]["generation"]+1,
                "unexpected gateway patch response")
        state["slots"][slot]=snapshot_dep(updated)
        if undo:
            require(pending["done"].pop()==slot,"gateway rollback order changed")
        else:
            pending["done"].append(slot)
        del pending["sending"]
        save()
        try:
            self.call("rollout","status","deployment/"+updated["metadata"]["name"],"--timeout=90s",timeout=100)
        except ValueError:
            # The kubectl adapter wraps a rollout timeout in ValueError. Prove
            # that the *acknowledged* revision is still ours before undoing.
            now=self.dep(slot)
            self.verify_spec(slot,now)
            if project_lifecycle._healthy(now):
                raise
            raise ProbeFailure("gateway rollout not healthy") from None
        except (TimeoutError,RuntimeError):
            raise ProbeFailure("gateway rollout not healthy") from None
        self.approved[slot]=self.healthy(slot)
        self.fronts.reopen(slot,save)
        healthy_entry(self.call,self.root)

    def undo(self,save):
        state=self.state
        pending=state["pending"]
        require(not pending.get("sending"),"unacknowledged patch")
        hold=pending.get("drain")
        if hold and hold["slot"] not in pending["done"]:
            self.fronts.reopen(hold["slot"],save)
        for slot in reversed(list(pending["done"])):
            self.replace(slot,pending["from"],save,undo=True)
        self.check()
        require("drain" not in pending and self.instances()==self.approved,"gateway recovery incomplete")
        del state["pending"]
        state["phase"]="reverted"
        save()

    def switch(self,action,target,save):
        state=self.state
        if state.get("pending"):
            require(action=="rollback","recover the prior switch first")
            self.undo(save)
            return
        self.check()
        require(self.instances()==self.approved,"gateway scope changed")
        state.update(phase="switching",pending={"from":state["active"],"to":target,"done":[],
                                               "before":copy.deepcopy(state["slots"])})
        save()
        try:
            for slot in (SLOTS if action=="switch" else tuple(reversed(SLOTS))):
                self.replace(slot,target,save,undo=False)
            self.check()
            require(self.instances()==self.approved,"gateway changed before final confirmation")
        except ProbeFailure:
            # Only an acknowledged patch with exact live ownership is reversible.
            self.undo(save)
            return "verified"
        state["previous"],state["active"]=state["active"],target
        state.pop("staged",None)
        del state["pending"]
        state["phase"]="nginx" if target==ORIGINAL else "envoy"
        save()


def execute(args,call,identity,req,source,journal=None):
    import project_runtime
    op,deploy=project_runtime.request(req)
    action=project_runtime.ENVOY[op]
    root=checkpoint.snapshot(source)
    project_scaling.stable_writer(args,call,root)
    require(identity[:3]==(args.namespace_uid,root["singleBinding"]["deployment/"+args.project+"-pg"],
                          args.operation),"gateway project identity changed")
    previous=journal.read() if journal else (checkpoint.snapshot(path(args)) if path(args).exists() else None)
    manager=Gateways(args,call,root,previous)
    target,count=manager.plan(action,req)
    info=manager.review(target)
    proof=digest([op,identity,manager.election,previous,manager.state,manager.images,
                  manager.approved,info,target,getattr(manager,"wanted",None)])
    if not deploy:
        return dict(operation=op,review=info,count=count,proof=proof)
    require(journal and count and secrets.compare_digest(proof,req["proof"]),"stale gateway approval")

    def save():
        nonlocal previous
        require(journal.read()==previous,"gateway receipt changed")
        journal.write(manager.state)
        previous=copy.deepcopy(manager.state)

    try:
        if action in ("stage","configure"):
            manager.stage(target,save)
        elif manager.switch(action,target,save)=="verified":
            return dict(compensation="verified")
    except Exception:
        # Preserve unacknowledged patch intents verbatim. Never adopt a
        # same-name Secret, a changed Deployment or an unknown Pod on retry.
        if previous and previous.get("pending") and journal.read()==previous:
            journal.write(dict(previous,phase="blocked"))
            return dict(compensation="blocked")
        raise
    return dict(operation=op,count=count,review=manager.review())


def handle(args,call,identity,req,source):
    with checkpoint.runtime_reader(source):
        if req["action"]=="lifecycleCheck":
            return execute(args,call,identity,req,source)
        with checkpoint.locked(path(args)) as journal:
            return execute(args,call,identity,req,source,journal)


def deploy_entry(args,call,nodes,req):
    """Prevent the original entry installer from overwriting a managed revision."""
    with checkpoint.runtime_reader(project_starter._state(args)),checkpoint.locked(path(args)) as journal:
        state=journal.read()
        if state:
            root=checkpoint.snapshot(project_starter._state(args))
            require(state["identity"]==v3_recovery.bind(root) and state["operation"]==args.operation
                    and state["active"]==ORIGINAL and not any(state.get(k) for k in
                    ("pending","staging","staged","previous")),"use the registered gateway release")
        return project_starter.entry_deploy(args,call,nodes,req)
