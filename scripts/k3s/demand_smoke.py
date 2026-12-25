"""One low-rate real HPA cycle. Only the private, disposable V3 lab."""
import json
from types import SimpleNamespace
import time

import compute_nodes
import demand_adapter
import metrics
import project_scaling as scaling
import v3_smoke

IMAGE="sbi-demand:lab8b"


def verify(call,args,journal):
    root=journal.read()
    a=SimpleNamespace(project="shop",namespace="lab",namespace_uid=root["identity"]["namespaceUID"],
                      cluster=args.authorize_cluster,operation=root["operation"])
    node=args.application_node
    def get(ref):
        return json.loads(call("get",ref,"-o","json"))
    nodes=[n for n,_ in compute_nodes._inventory(call)]
    identity=(a.namespace_uid,get("deployment/shop-pg")["metadata"]["uid"],a.operation,
              next(n["uid"] for n in nodes if n["name"]==node))
    def apply(policy):
        def invoke(action,**extra):
            writer=scaling.stable_writer(a,call,journal.read())
            return scaling.guard(a,call,nodes,identity,dict(action=action,policy=policy,**extra),writer=writer)
        approval=invoke("scalingCheck")
        assert invoke("scalingDeploy",proof=approval) is True
    demand_adapter.install(call,a,root,IMAGE,lab_node=node)
    call("wait","--for=condition=Available","apiservice/v1beta1.custom.metrics.k8s.io","--timeout=90s")
    time.sleep(24)  # include two Envoy samples and a CPU collection interval
    apply(dict(scaling.DEFAULT,enabled=True,maxReplicas=2,cpuPercent=90,restRps=1,functionsActive=1))
    url="http://"+get("service/shop-demand")["spec"]["clusterIP"]+":3000/"
    v3_smoke.lab.docker("exec",node,"sh","-ec",
        'for i in $(seq 1 180); do wget -q -T 2 -O /dev/null "$1"; sleep .35; done',"_",url,timeout=100)
    def ready(count):
        d=get("deployment/shop-rest")
        return d["spec"]["replicas"]==d["status"].get("readyReplicas")==count
    v3_smoke.lab.wait(lambda:ready(2),seconds=45)
    assert any(event["reason"]=="SuccessfulRescale" and event["involvedObject"]["name"]=="shop-rest"
               and "sbi_rest_rps" in event["message"] for event in get("events")["items"])
    print("REST scaled to 2 on actual Envoy requests. Waiting for normal stabilization.",flush=True)
    deadline=time.monotonic()+390
    while not ready(1):
        if time.monotonic()>deadline:
            raise RuntimeError("scale-down timeout")
        time.sleep(15)
    assert journal.read()==root
    apply(scaling.DEFAULT)
    scaling.stable_writer(a,call,root)
    print("PASS: 1 -> 2 -> 1, writer identity and synchronous streams verified")


if __name__=="__main__":
    v3_smoke.run(verify,version=v3_smoke.lab.NEW,ssh_hosts={},enable_dns=True,
                 extra_images=(IMAGE,metrics.ENVOY,"rancher/mirrored-coredns-coredns:1.14.1"),
                 cpu_metrics="rancher/mirrored-metrics-server:v0.8.0")
