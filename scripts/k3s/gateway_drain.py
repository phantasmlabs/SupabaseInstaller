"""Quiesce one registered TLS backend without dropping existing HAProxy sessions."""
import copy
import hashlib
import json
import time

import capacity
import checkpoint
import compute_nodes
import project_lifecycle
import standard_entry as entry
import standard_gateway as gateway
import topology
from ssh_deploy import require


FRONTS=("a","b","c")
FILE="haproxy.cfg"


def expected(original,slot=None):
    """Derive temporary data only from our own reviewed passthrough configuration."""
    if slot is None:
        return original
    require(slot in ("a","b") and original["kind"]=="ConfigMap","invalid gateway hold")
    result=copy.deepcopy(original)
    lines=result["data"][FILE].splitlines(keepends=True)
    i,=[i for i,line in enumerate(lines) if line.startswith("  server "+slot+" ")]
    require(":18443 check check-ssl " in lines[i] and " disabled" not in lines[i],
            "not a managed HTTPS backend")
    lines[i]=lines[i].rstrip("\n")+" disabled\n"
    at=lines.index("  bind :8404\n")+2
    require(lines[at-1]=="  mode http\n","missing private health listener")
    lines.insert(at,"  http-request return status 200 content-type text/plain string drained-"+slot+
                 " if { path /drained-"+slot+" } { nbsrv(gateways) eq 1 }\n")
    result["data"][FILE]="".join(lines)
    return result


def digest(value):
    return hashlib.sha256(checkpoint._encode(value)).hexdigest()


def reload_command(wanted):
    import re
    require(re.fullmatch("[0-9a-f]{64}",wanted),"invalid HAProxy config digest")
    script=('test /proc/1/exe -ef /usr/local/sbin/haproxy; '
            'test "$(sha256sum /config/haproxy.cfg)" = "'+wanted+'  /config/haproxy.cfg"; '
            'haproxy -c -f /config/haproxy.cfg >/dev/null; kill -USR2 1')
    return ("sh","-ec",script)


def entry_pins(call,root,host,receipt):
    """Normalize only the exact temporary data recorded in the local transaction."""
    require(entry.managed(call,root),"external TLS ingress")
    hold=(receipt or {}).get("pending",{}).get("drain",{})
    pins={}
    for original in entry.render(root,"haproxy:3.0",host,gateway.PORT):
        ref=original["kind"].lower()+"/"+original["metadata"]["name"]
        obj=entry.fetch(call,ref,root["namespace"],root["operation"])
        m=obj["metadata"]
        require(m["uid"] and not m.get("ownerReferences"),"foreign HAProxy resource")
        projected=original
        if original["kind"]=="ConfigMap":
            label=m["labels"][entry.SLOT]
            if label in hold.get("disabled",[]):
                projected=expected(original,hold["slot"])
            require(not obj.get("binaryData") and not obj.get("immutable"),"unmanaged HAProxy config")
            if receipt:
                require(project_lifecycle._pins(m)==receipt["fronts"][label]["config"],"entry config revision changed")
        if original["kind"]=="Deployment":
            require(project_lifecycle._healthy(obj) and not obj["spec"].get("paused"),"HAProxy replica unavailable")
        entry.verify_object(obj,projected)
        pins[ref]=[m["uid"],digest(obj.get("spec",original.get("data"))),digest(m["labels"]),digest(m["annotations"])]
    return pins


class Frontends:
    def __init__(self,manager):
        self.m=manager
        self.call=manager.call
        self.root=manager.root
        self.maps={obj["metadata"]["labels"][entry.SLOT]:obj
                   for obj in entry.render(self.root,"haproxy:3.0",manager.inputs["host"],gateway.PORT)
                   if obj["kind"]=="ConfigMap"}
        observed={label:self.identify(label) for label in FRONTS}
        require(manager.state.setdefault("fronts",observed)==observed,"HAProxy membership changed")

    def identify(self,label):
        name=self.maps[label]["metadata"]["name"]
        dep=entry.fetch(self.call,"deployment/"+name,self.root["namespace"],self.root["operation"])
        selector=entry.ENTRY+"="+self.root["operation"]+","+entry.SLOT+"="+label
        pod,=topology._items(self.call,"pods","-l",selector)
        rs=capacity._owner(pod,"ReplicaSet")
        parent,=[r for r in topology._items(self.call,"replicasets","-l",selector)
                 if r["metadata"]["uid"]==rs and not r["metadata"].get("deletionTimestamp")]
        m=pod["metadata"]
        live=pod["spec"]
        spec=dep["spec"]["template"]["spec"]
        status,=pod["status"]["containerStatuses"]
        require(dep["metadata"]["uid"]==self.m.inputs["pins"]["deployment/"+name][0]
                and capacity._owner(parent,"Deployment")==dep["metadata"]["uid"]
                and not m.get("deletionTimestamp") and m["namespace"]==self.root["namespace"]
                and topology._ready(pod) and live["nodeName"]==spec["nodeName"]
                and not any(live.get(k) for k in ("automountServiceAccountToken","initContainers",
                    "ephemeralContainers","hostNetwork","hostPID","hostIPC"))
                and live["containers"]==spec["containers"] and live["volumes"]==spec["volumes"]
                and status["name"]=="entry" and status["ready"] and status["containerID"]
                and status["imageID"] and "running" in status["state"],"HAProxy process binding changed")
        cfg=self.config(label)
        require(cfg["metadata"]["uid"]==self.m.inputs["pins"]["configmap/"+name][0],"entry config replaced")
        return dict(name=m["name"],uid=m["uid"],container=status["containerID"],restarts=status["restartCount"],
                    image=status["imageID"],config=project_lifecycle._pins(cfg["metadata"]))

    def config(self,label):
        name=self.maps[label]["metadata"]["name"]
        return entry.fetch(self.call,"configmap/"+name,self.root["namespace"],self.root["operation"])

    def checked(self,label):
        approved=self.m.state["fronts"][label]
        require(self.identify(label)==approved,"HAProxy instance or config changed")
        return "pod/"+approved["name"]

    def patch(self,label,before,after,*,dry=False):
        m=before["metadata"]
        pins=self.m.state["fronts"][label]["config"]
        require(project_lifecycle._pins(m)==pins,"entry config changed before patch")
        tests=[dict(op="test",path="/metadata/"+k,value=v) for k,v in pins.items()]
        tests.extend([dict(op="test",path="/metadata/annotations",value=m["annotations"]),
                      dict(op="test",path="/data",value=before["data"]),
                      dict(op="replace",path="/data",value=after["data"])])
        reply=json.loads(self.call("patch","configmap/"+m["name"],"--type=json","--patch-file=/dev/stdin",
                             "-o","json",*(["--dry-run=server"] if dry else []),body=checkpoint._encode(tests)))
        entry.verify_object(reply,after)
        meta=reply["metadata"]
        require(meta["uid"]==m["uid"] and meta["resourceVersion"] and not meta.get("deletionTimestamp")
                and not meta.get("ownerReferences") and meta["annotations"]==m["annotations"]
                and meta["labels"]==m["labels"] and not reply.get("binaryData") and not reply.get("immutable")
                and (dry or meta["resourceVersion"]!=m["resourceVersion"]),"unexpected HAProxy config admission")
        return project_lifecycle._pins(meta)

    def prepare(self):
        for label in FRONTS:
            self.checked(label)
            current=self.config(label)
            for slot in ("b","a",None):
                self.patch(label,current,expected(self.maps[label],slot),dry=True)

    def endpoint(self,pod,slot):
        token="drained-"+slot if slot else "paired"
        url="/api/v1/namespaces/"+self.root["namespace"]+"/pods/http:"+pod.split("/")[1]+":8404/proxy/"+token
        try:
            return self.call("get","--raw="+url,timeout=5).strip()==token.encode()
        except ValueError:
            return False

    def activate(self,label,slot):
        pod=self.checked(label)
        config=expected(self.maps[label],slot)
        wanted=hashlib.sha256(config["data"][FILE].encode()).hexdigest()
        # The original HAProxy runs as an unprivileged master (-W, PID 1).
        # Validate the exact projected bytes before a graceful worker reload.
        for _ in range(90):
            checksum=self.call("exec",pod,"-c","entry","--","sha256sum","/config/haproxy.cfg",timeout=6)
            if checksum.split()[0]==wanted.encode():
                break
            time.sleep(2)
        else:
            raise ValueError("entry configuration has not reached the registered Pod")
        if not self.endpoint(pod,slot):
            self.checked(label)
            self.call("exec",pod,"-c","entry","--",*reload_command(wanted),timeout=10)
        for _ in range(20):
            if self.endpoint(pod,slot):
                self.checked(label)
                return
            time.sleep(1)
        raise ValueError("entry reload or serving backend not confirmed")

    def route(self,slot,save):
        pending=self.m.state["pending"]
        drain=pending["drain"]
        require(slot is None or slot==drain["slot"],"different drain in progress")
        for label in FRONTS:
            before=drain["slot"] if label in drain["disabled"] else None
            if before==slot:
                continue
            self.m.check()
            self.checked(label)
            current=self.config(label)
            entry.verify_object(current,expected(self.maps[label],before))
            target=expected(self.maps[label],slot)
            self.patch(label,current,target,dry=True)
            pending["sending"]=dict(front=label,config=project_lifecycle._pins(current["metadata"]),
                                    target=digest(target["data"]))
            save()
            pins=self.patch(label,current,target)
            self.m.state["fronts"][label]["config"]=pins
            if slot:
                drain["disabled"].append(label)
            else:
                drain["disabled"].remove(label)
            del pending["sending"]
            save()
        for label in FRONTS:
            self.activate(label,slot)
        self.m.check()
        require(all(self.endpoint(self.checked(label),slot) for label in FRONTS),"entry routing not confirmed")

    def drain(self,slot,save):
        pending=self.m.state["pending"]
        hold=pending.setdefault("drain",dict(slot=slot,disabled=[]))
        require(hold["slot"]==slot,"another gateway is draining")
        save()
        self.route(slot,save)
        if hold.get("empty"):
            return True
        selected=gateway.LABEL+"="+self.root["operation"]+"-"+slot
        require(self.m.healthy(slot)==self.m.approved[slot],"gateway restarted while draining")
        for _ in range(30):
            pod,=topology._items(self.call,"pods","-l",selected)
            require(pod["metadata"]["uid"]==self.m.approved[slot][0],"draining gateway was replaced")
            if compute_nodes.listener_idle(self.call,pod,"gateway",format(8443,"04X")):
                hold["empty"]=True
                save()
                return True
            time.sleep(1)
        return False

    def reopen(self,slot,save):
        pending=self.m.state["pending"]
        hold=pending["drain"]
        require(hold["slot"]==slot and self.m.healthy(slot)==self.m.approved[slot],
                "gateway not approved for admission")
        hold.pop("empty",None)
        save()
        self.route(None,save)
        del pending["drain"]
        save()
