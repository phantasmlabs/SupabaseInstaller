#!/usr/bin/env python3
"""Converge an existing two-gateway installation to A or restore its second replica."""
import argparse
import copy
import hashlib
import json
import os
import stat
from pathlib import Path
import sys

sys.path.insert(0,str(Path(__file__).resolve().parent))
import checkpoint
import compute
from compute import require
import core_pg
import elastic_host
import release
import social_gateway as social

PRIMARY, SECONDARY, MANAGER = "oauth-gateway", "oauth-gateway-b", "social-manager"
HOST = "kubernetes.io/hostname"
COUNT = "K3S_SOCIAL_GATEWAYS"


def can_mount(pv, claim, anchor, moving, volume_uid):
    spec, metadata = pv["spec"], claim["metadata"]
    ref = spec["claimRef"]
    require(pv["status"]["phase"]==claim["status"]["phase"]=="Bound" and
            claim["spec"]["volumeName"]==pv["metadata"]["name"] and
            all(ref[k]==metadata[k] for k in ("uid","namespace","name")) and
            claim["spec"].get("volumeMode","Filesystem")=="Filesystem" and
            set(claim["spec"]["accessModes"]) in ({"ReadWriteOnce"},{"ReadWriteOncePod"}),
            "expected the original bound single-writer Manager PVC")
    if moving:
        require(volume_uid and pv["metadata"]["uid"]==volume_uid and spec.get("csi",{}).get("volumeHandle")
                and not ({"hostPath","local"} & spec.keys()),"moving Manager requires an approved portable CSI volume")
    if spec.get("nodeAffinity"):
        terms = spec["nodeAffinity"]["required"]["nodeSelectorTerms"]
        labels = anchor["metadata"]["labels"]
        require(any(not term.get("matchFields") and term.get("matchExpressions") and all(
                exp["operator"]=="In" and labels.get(exp["key"]) in exp["values"]
                for exp in term["matchExpressions"]) for term in terms),"Manager PV not eligible on A")


def validate(obj, expected, hostname):
    """Allow only the three intended changes to the rendered resources."""
    spec = copy.deepcopy(expected)
    if obj["kind"]=="Deployment":
        name = spec["metadata"]["name"]
        src = obj["spec"]["template"]["spec"]
        target = spec["spec"]["template"]["spec"]
        require(not src.get("nodeName") and not src.get("initContainers") and not src.get("hostNetwork")
                and not src.get("hostPID") and not src.get("hostIPC") and not obj["spec"].get("paused")
                and not any(k in src["containers"][0] for k in ("command","args","envFrom"))
                and obj["spec"]["selector"]==spec["spec"]["selector"],"deployment changed")
        if name==SECONDARY:
            require(obj["spec"]["replicas"] in (0,1),"unexpected secondary replicas")
            spec["spec"]["replicas"]=obj["spec"]["replicas"]
        if src.get("nodeSelector"):
            require(name!=SECONDARY and src["nodeSelector"]=={HOST:hostname},"unexpected placement")
        if name==MANAGER:
            require(not src.get("affinity"),"unexpected Manager affinity")
            env = target["containers"][0]["env"]
            index, = [i for i,v in enumerate(env) if v["name"]==COUNT]
            count = src["containers"][0]["env"][index]["value"]
            require(count in ("1","2"),"unexpected gateway count")
            env[index]["value"]=count
    elif obj["kind"]=="Service":
        require(obj["spec"]["selector"]==spec["spec"]["selector"] and not obj["spec"].get("externalIPs")
                and obj["spec"].get("publishNotReadyAddresses",False)==spec["spec"].get("publishNotReadyAddresses",False),
                "service route changed")
    require(elastic_host.matches(obj,spec),"resource differs from original social manifest")


def canonical(docs, project):
    """Derive references, then re-render. A hand-edited template cannot bypass validation."""
    pod = docs["deployment/"+MANAGER]["spec"]["template"]["spec"]
    gateway = docs["deployment/"+PRIMARY]["spec"]["template"]["spec"]
    container = pod["containers"][0]
    env = {v["name"]:v for v in container["env"]}
    secrets = {v["name"]:v["secret"]["secretName"] for v in pod["volumes"] if "secret" in v}
    claim, = [v["persistentVolumeClaim"]["claimName"] for v in pod["volumes"] if v["name"]=="data"]
    args = argparse.Namespace(manager_image=container["image"],gateway_image=gateway["containers"][0]["image"],
        manager_tls=secrets["bridge"],gateway_tls=gateway["volumes"][0]["secret"]["secretName"],
        credentials=env["MASTER_ENCRYPTION_KEY"]["valueFrom"]["secretKeyRef"]["name"],pvc=claim,
        manager_origin=env["PUBLIC_ORIGIN"]["value"],login_origin=env["SOCIAL_GATEWAY_ORIGIN"]["value"],
        single=False,grant_tls=secrets.get("quorum"))
    rendered = social.render(project,args)
    require(len(docs)==len(rendered) and all(docs[v["kind"].lower()+"/"+v["metadata"]["name"]]==v
            for v in rendered),"unrecognized deployment manifest")


class Resize:
    def __init__(self,call,journal,record,manifest,mode,cluster,accept_single,volume_uid):
        self.call,self.journal,self.mode = call,journal,mode
        require(mode in ("single","pair") and cluster==record["cluster"] and (mode=="pair" or accept_single),
                "authorize the installation and explicitly accept single-node operation")
        project = social.binding(record,call)
        self.ns = project["namespace"]
        self.anchor = record["database"]["node"]
        node = self.get("node/"+self.anchor["name"])
        live = compute.nodes._node(node)
        self.hostname = node["metadata"]["labels"][HOST]
        require(live["schedulable"] and live["control"] and compute.pin(live)==compute.pin(self.anchor),
                "anchor changed or unavailable")
        self.docs = {obj["kind"].lower()+"/"+obj["metadata"]["name"]:obj for obj in manifest["items"]}
        expected = {"deployment/"+k for k in (PRIMARY,SECONDARY,MANAGER)}
        expected.update("service/"+k for k in (PRIMARY,SECONDARY,MANAGER,"social-bridge",PRIMARY+"-all"))
        config, = [v for v in self.docs.values() if v["kind"]=="ConfigMap"]
        expected.add("configmap/"+config["metadata"]["name"])
        require(set(self.docs)==expected and len(expected)==len(manifest["items"]) and
                all(v["metadata"]["namespace"]==self.ns for v in self.docs.values()) and
                json.loads(config["data"]["project.json"])==project and config["immutable"],
                "expected original dual-gateway manifest for this project")
        canonical(self.docs,project)
        self.ids = {}
        for ref in self.docs:
            self.bound(ref)
        manager = self.docs["deployment/"+MANAGER]["spec"]["template"]["spec"]
        data, = [v for v in manager["volumes"] if v["name"]=="data"]
        self.claim = data["persistentVolumeClaim"]["claimName"]
        pvc = self.pin("pvc/"+self.claim)
        self.volume = pvc["spec"]["volumeName"]
        pv = self.pin("pv/"+self.volume)
        for obj in self.docs.values():
            if obj["kind"]=="Deployment":
                spec = obj["spec"]["template"]["spec"]
                for v in spec["volumes"]:
                    if "secret" in v:
                        self.pin("secret/"+v["secret"]["secretName"])
                for env in spec["containers"][0]["env"]:
                    if "valueFrom" in env:
                        self.pin("secret/"+env["valueFrom"]["secretKeyRef"]["name"])
        digest = hashlib.sha256(json.dumps(manifest,sort_keys=True).encode()).hexdigest()
        self.state = journal.read()
        identity = dict(operation=project["operation"],cluster=cluster,identity=digest,ids=self.ids,
                        anchor=list(compute.pin(self.anchor)),hostname=self.hostname)
        require(mode!="pair" or self.state,"run single before restoring the gateway pair")
        if self.state:
            require(all(self.state.get(k)==v for k,v in identity.items()),"social resize binding changed")
            require(self.state.get("pending") in (None,mode),"finish current social resize first")
        else:
            self.state = identity
        placements = self.owners()
        source = self.state.get("source",placements[0] if placements else None)
        require(source and all(n in (source,self.anchor["name"]) for n in placements),"unknown Manager location")
        self.moving = source!=self.anchor["name"]
        if self.moving:
            cores = record["database"]["replication"]["identity"]["cores"]
            origin, = [n for n in cores if n["name"]==source]
            old = compute.nodes._node(self.get("node/"+source))
            require(old["ready"] and old["control"] and compute.pin(old)==compute.pin(origin),
                    "Manager source node is not a verified active core")
        can_mount(pv,pvc,node,self.moving,volume_uid)
        if not self.state.get("pending"):
            require(len(placements)==1,"expected one running Manager")
            self.ready(MANAGER)
            self.ready(PRIMARY)
            if self.bound("deployment/"+SECONDARY)["spec"]["replicas"]:
                self.ready(SECONDARY)
            self.state.update(pending=mode,source=source)
            journal.write(self.state)

    def get(self,ref):
        obj = json.loads(self.call("get",ref,"-o","json"))
        require(not obj["metadata"].get("deletionTimestamp"),"resource being removed")
        return obj

    def pin(self,ref):
        obj = self.get(ref)
        uid = obj["metadata"]["uid"]
        if ref.startswith("secret/"):
            # A Secret may be edited without replacing its UID. Pin the payload without persisting it.
            uid += ":"+hashlib.sha256(json.dumps(obj["data"],sort_keys=True).encode()).hexdigest()
        require(uid and uid==self.ids.setdefault(ref,uid),"resource replaced")
        return obj

    def bound(self,ref):
        obj = self.pin(ref)
        validate(obj,self.docs[ref],self.hostname)
        return obj

    def pods(self):
        return json.loads(self.call("get","pods","-o","json"))["items"]

    def owners(self):
        users = [p for p in self.pods() if any(v.get("persistentVolumeClaim",{}).get("claimName")==self.claim
                 for v in p["spec"].get("volumes",[]))]
        require(len(users)<=1 and all(self.owned(p,MANAGER) for p in users),"unexpected Manager PVC consumer")
        return [p["spec"]["nodeName"] for p in users if p["spec"].get("nodeName")]

    def owned(self,pod,name):
        owner, = [o for o in pod["metadata"]["ownerReferences"] if o.get("controller")]
        require(owner["kind"]=="ReplicaSet","unexpected pod owner")
        rs = self.get("replicaset/"+owner["name"])["metadata"]
        return rs["uid"]==owner["uid"] and any(v.get("controller") and v["kind"]=="Deployment" and
             v["uid"]==self.ids["deployment/"+name] for v in rs["ownerReferences"])

    def endpoints(self,name):
        return sorted(a["targetRef"]["uid"] for group in self.get("endpoints/"+name).get("subsets",[])
                      for a in group.get("addresses",[]))

    def ready(self,name,local=False):
        self.call("rollout","status","deployment/"+name,"--timeout=180s")
        labels = self.bound("service/"+name)["spec"]["selector"]
        def check():
            candidates = [p for p in self.pods() if elastic_host.matches(p["metadata"].get("labels",{}),labels)]
            if len(candidates)!=1:
                return False
            pod = candidates[0]
            uid = pod["metadata"]["uid"]
            return (not pod["metadata"].get("deletionTimestamp") and compute.nodes.topology._ready(pod)
                    and (not local or pod["spec"]["nodeName"]==self.anchor["name"])
                    and self.owned(pod,name) and self.endpoints(name)==[uid])
        core_pg.wait(check)

    def change(self,name,changes):
        for ref in self.docs:
            self.bound(ref)
        for ref in self.ids.keys()-self.docs.keys():
            self.pin(ref)
        ref = "deployment/"+name
        doc = self.bound(ref)
        patch = [dict(op="test",path="/metadata/resourceVersion",value=doc["metadata"]["resourceVersion"])]
        for path,value in changes:
            patch.append(dict(op="add",path=path,value=value))
        self.call("patch",ref,"--type=json","-p",json.dumps(patch))

    def run(self):
        pair = self.mode=="pair"
        if not pair and self.bound("deployment/"+SECONDARY)["spec"]["replicas"]:
            self.ready(PRIMARY)
            self.change(SECONDARY,[("/spec/replicas",0)])
        if not pair:
            core_pg.wait(lambda:not self.endpoints(SECONDARY) and not any(
                p["metadata"].get("labels",{}).get("sbi-social-instance")==SECONDARY for p in self.pods()))
        if self.moving and "nodeSelector" not in self.bound("deployment/"+MANAGER)["spec"]["template"]["spec"]:
            require(self.owners()==[self.state["source"]],"Manager moved unexpectedly")
        local = "/spec/template/spec/nodeSelector"
        for name in (MANAGER,PRIMARY):
            src = self.bound("deployment/"+name)["spec"]["template"]["spec"]
            ops = [] if src.get("nodeSelector") else [(local,{HOST:self.hostname})]
            if name==MANAGER:
                for i,v in enumerate(src["containers"][0]["env"]):
                    if v["name"]==COUNT and v["value"]!=("2" if pair else "1"):
                        ops.append(("/spec/template/spec/containers/0/env/"+str(i)+"/value","2" if pair else "1"))
            if ops:
                self.change(name,ops)
            self.ready(name,True)
        require(self.owners()==[self.anchor["name"]],"Manager volume not on A")
        if self.moving:
            attached = json.loads(self.call("get","volumeattachments","-o","json"))["items"]
            require(all(v["spec"]["nodeName"]==self.anchor["name"] for v in attached
                        if v["spec"]["source"].get("persistentVolumeName")==self.volume),"Manager volume still attached elsewhere")
        if pair:
            if not self.bound("deployment/"+SECONDARY)["spec"]["replicas"]:
                self.change(SECONDARY,[("/spec/replicas",1)])
            self.ready(SECONDARY)
            peer, = [p for p in self.pods() if p["metadata"].get("labels",{}).get("sbi-social-instance")==SECONDARY]
            require(peer["spec"]["nodeName"]!=self.anchor["name"],"gateways share a host")
        for ref in self.docs:
            self.bound(ref)
        selected = [PRIMARY,SECONDARY] if pair else [PRIMARY]
        require(self.endpoints(MANAGER)==self.endpoints("social-bridge") and len(self.endpoints(MANAGER))==1,
                "bridge and Manager diverged")
        expected = sorted(self.endpoints(k)[0] for k in selected)
        require(len(set(expected))==len(selected),"gateway routes overlap")
        core_pg.wait(lambda:self.endpoints(PRIMARY+"-all")==expected)
        self.state.pop("source")
        self.state.update(pending=None,completed=self.mode)
        self.journal.write(self.state)
        return self.mode


def resize(call, journal, record, manifest, mode, cluster, accept_single=False, volume_uid=None):
    return Resize(call,journal,record,manifest,mode,cluster,accept_single,volume_uid).run()


if __name__=="__main__":
    parser = argparse.ArgumentParser(description=__doc__,allow_abbrev=False)
    parser.add_argument("mode",choices=("single","pair"))
    for name in ("host-state","state","manifest"):
        parser.add_argument("--"+name,type=Path,required=True)
    parser.add_argument("--kubeconfig",required=True)
    parser.add_argument("--authorize-cluster",required=True)
    parser.add_argument("--authorize-volume")
    parser.add_argument("--accept-single",action="store_true")
    args = parser.parse_args()
    try:
        with checkpoint.locked(args.host_state) as host,checkpoint.locked(args.state) as state:
            record = host.read()
            info = args.manifest.lstat()
            require(stat.S_ISREG(info.st_mode) and info.st_uid==os.geteuid() and not info.st_mode & 0o022,
                    "expected a trusted local manifest")
            manifest = json.loads(args.manifest.read_text(),object_pairs_hook=compute.unique)
            call = release.kubectl(args.kubeconfig,record["namespace"])
            print(resize(call,state,record,manifest,args.mode,args.authorize_cluster,args.accept_single,args.authorize_volume))
    except (ValueError,KeyError,IndexError,TypeError,AttributeError,OSError,RuntimeError):
        sys.exit("social resize blocked; retain resources, verify original bindings, volume, placement and health")
