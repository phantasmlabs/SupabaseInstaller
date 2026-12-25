"""One authenticated Functions cycle and one meter loss on disposable nodes."""
from pathlib import Path
from types import SimpleNamespace
import json
import tempfile
import time

import compute_nodes
import demand_adapter
import metrics
import project_scaling as scaling
import v3_smoke

IMAGE="sbi-demand:lab9-final"
# Calculate an order total across a simulated asynchronous fulfilment step.
SOURCE="""Deno.serve(async req=>{
  const order=await req.json()
  if(order.wait) await new Promise(resolve=>setTimeout(resolve,8000))
  return Response.json({id:order.id,total:order.lines.reduce((a,b)=>a+b.qty*b.price,0)})
})"""


def run(verify,*,isolate=False):
    with tempfile.TemporaryDirectory() as root:
        customer=Path(root)/"orders"
        customer.mkdir()
        (customer/"index.ts").write_text(SOURCE)
        v3_smoke.run(verify,version=v3_smoke.lab.NEW,ssh_hosts={},enable_dns=True,network_policy=isolate,
                     functions_dir=root,meter_worker=True,
                     extra_images=(IMAGE,metrics.ENVOY,"rancher/mirrored-coredns-coredns:1.14.1"),
                     cpu_metrics="rancher/mirrored-metrics-server:v0.8.0")


class Drill:
    def __init__(self,call,args,journal):
        self.call,self.args,self.journal=call,args,journal
        self.root=root=journal.read()
        self.a=SimpleNamespace(project="shop",namespace="lab",namespace_uid=root["identity"]["namespaceUID"],
                               cluster=args.authorize_cluster,operation=root["operation"])
        self.app=args.application_node
        self.worker=args.meter_node
        assert self.worker==self.app.removesuffix("-app")+"-meter" and self.app.startswith("sbi-v3-")
        self.nodes=[n for n,_ in compute_nodes._inventory(call)]
        self.hosts={n["name"]:n["uid"] for n in self.nodes if n["name"] in (self.app,self.worker)}
        self.identity=(self.a.namespace_uid,self.get("deployment/shop-pg")["metadata"]["uid"],
                       self.a.operation,self.hosts[self.app])
        self.template=self.get("deployment/shop-functions")["spec"]["template"]
        name=next(v["configMap"]["name"] for v in self.template["spec"]["volumes"] if v["name"]=="source")
        self.config="configmap/"+name
        self.original=self.get(self.config)
        assert self.original["data"]["orders.index.ts"]==SOURCE

    def get(self,ref):
        return json.loads(self.call("get",ref,"-o","json"))

    def setup(self,*,isolate=False):
        import cluster_join
        import secrets
        scaling.stable_writer(self.a,self.call,self.root)
        guard=secrets.token_hex(16)
        member=next(n for n in self.nodes if n["name"]==self.worker)
        _,obj=compute_nodes._pin(self.call,self.worker,member["ip"],member["uid"])
        assert not obj["spec"].get("taints") and cluster_join.PROJECT not in obj["metadata"]["labels"]
        ops=[dict(op="test",path="/metadata/"+key,value=obj["metadata"][key]) for key in ("uid","resourceVersion")]
        ops.append(dict(op="add",path="/spec/taints",value=[dict(key=cluster_join.GUARD,value=guard,effect="NoSchedule")]))
        self.call("patch","node/"+self.worker,"--type=json","-p",json.dumps(ops))
        cluster_join._admit(self.call,self.worker,member["ip"],guard,self.a.operation)
        review=None
        if isolate:
            import v3_isolation as net
            for role,port in metrics.PORTS.items():
                gates=[net.labels({net.gateway.LABEL:self.a.operation+"-"+slot}) for slot in "ab"]
                if role=="rest":
                    gates.append(net.labels({"sbi-v3-app":"shop-storage"}))
                policy=dict(kind="NetworkPolicy",apiVersion="networking.k8s.io/v1",
                            metadata=dict(namespace="lab",name="shop-isolate-"+role,
                                          annotations={cluster_join.OWNER:self.a.operation}),
                            spec=dict(podSelector=dict(matchLabels=metrics._labels("shop",role)),
                                      policyTypes=["Ingress"],ingress=[net.rule("from",gates,port)]))
                self.call("create","-f","-",body=json.dumps(policy).encode())
            self.baseline=demand_adapter.policy_inventory(self.call,self.a)
            _,review=demand_adapter.network_plan(self.call,self.a,self.baseline)
        demand_adapter.install(self.call,self.a,self.root,IMAGE,hosts=self.hosts,lab_node=self.app,
                               network_digest=review)
        self.call("wait","--for=condition=Available","apiservice/v1beta1.custom.metrics.k8s.io","--timeout=90s")

    def apply(self,policy):
        def invoke(action,**extra):
            writer=scaling.stable_writer(self.a,self.call,self.journal.read())
            return scaling.guard(self.a,self.call,self.nodes,self.identity,dict(action=action,policy=policy,**extra),writer=writer)
        approval=invoke("scalingCheck")
        assert invoke("scalingDeploy",proof=approval) is True

    def endpoints(self):
        slices=json.loads(self.call("get","endpointslices","-l","kubernetes.io/service-name=shop-demand","-o","json"))
        result={}
        for item in slices["items"]:
            owner,=item["metadata"]["ownerReferences"]
            assert owner["kind"]=="Service" and owner["uid"]==self.svc["metadata"]["uid"]
            for endpoint in item["endpoints"]:
                if endpoint["conditions"].get("ready"):
                    ref=endpoint["targetRef"]
                    node=endpoint["nodeName"]
                    assert node in self.hosts and node not in result and ref["kind"]=="Pod"
                    result[node]=(ref["name"],ref["uid"],endpoint["addresses"][0])
        return result

    def order(self,addresses,rounds=1,source="deployment/shop-storage"):
        # Keep the anon credential inside the fixture. No token in argv or logs.
        code="""
        const urls=process.argv.slice(2).map(ip=>'http://'+ip+':9000/orders')
        const n=Number(process.argv[1])
        async function submit(url,idx){
          const id='order-'+idx
          const response=await fetch(url,{method:'POST',headers:{Authorization:'Bearer '+process.env.ANON_KEY,
             'Content-Type':'application/json'},body:JSON.stringify({id,wait:n>1,lines:[{qty:2,price:125},{qty:1,price:30}]})})
          const result=await response.json()
          if(!response.ok||result.total!==280||result.id!==id)throw Error('order mismatch')
        }
        ;(async()=>{
          if((await fetch(urls[0])).status!==401)throw Error('missing auth')
          for(let i=0;i<n;i++)await Promise.all(urls.map((url,k)=>submit(url,i*10+k)))
          process.stdout.write("ok")
        })().catch(()=>process.exit(1))
        """
        assert self.call("exec",source,"--","node","-e",code,str(rounds),*addresses,timeout=100).strip()==b"ok"

    def ready(self,count,role="functions"):
        d=self.get("deployment/shop-"+role)
        return d["spec"]["replicas"]==d["status"].get("readyReplicas")==count

    def signal(self):
        from urllib.parse import quote
        role=metrics._labels("shop","functions")
        selector=quote(",".join(k+"="+v for k,v in role.items()),safe="")
        path="/apis/custom.metrics.k8s.io/v1beta1/namespaces/lab/pods/*/sbi_functions_active?labelSelector="
        page=json.loads(self.call("get","--raw",path+selector))
        return sum(int(row["value"]) for row in page["items"])

    def begin(self,rest=False):
        self.svc=self.get("service/shop-demand")
        self.ip=self.svc["spec"]["clusterIP"]
        self.initial=self.endpoints()
        assert self.initial.keys()==self.hosts.keys()
        self.order([self.ip])
        self.apply(dict(scaling.DEFAULT,enabled=True,maxReplicas=2,cpuPercent=90,restRps=1 if rest else 100,functionsActive=1))
        print("Two distinct Ready endpoints and authenticated order confirmed",flush=True)

    def failure(self):
        # Only the additional lab worker is cordoned. Do not touch the writer,
        # controller or app host. The eviction API must honor the PDB.
        assert self.endpoints()==self.initial
        scaling.stable_writer(self.a,self.call,self.root)
        name,uid,_=self.initial[self.worker]
        def cordon(value):
            obj=self.get("node/"+self.worker)
            assert obj["metadata"]["uid"]==self.hosts[self.worker]
            assert obj["spec"].get("unschedulable",False)!=value
            ops=[dict(op="test",path="/metadata/"+k,value=obj["metadata"][k]) for k in ("uid","resourceVersion")]
            ops.append(dict(op="add",path="/spec/unschedulable",value=value))
            self.call("patch","node/"+self.worker,"--type=json","-p",json.dumps(ops))
        cordon(True)
        try:
            evict=dict(kind="Eviction",apiVersion="policy/v1",metadata=dict(name=name,namespace="lab"),
                       deleteOptions=dict(preconditions=dict(uid=uid)))
            self.call("create","--raw","/api/v1/namespaces/lab/pods/"+name+"/eviction","-f","-",
                      body=json.dumps(evict).encode())
            v3_smoke.lab.wait(lambda:self.endpoints()=={self.app:self.initial[self.app]},seconds=30)
            self.order([self.ip])
            time.sleep(6)
            assert self.signal()==0 and self.endpoints()=={self.app:self.initial[self.app]}
            print("Survivor served order and aggregated API while replacement unschedulable",flush=True)
        finally:
            cordon(False)
        self.call("rollout","status","deployment/shop-demand","--timeout=90s")
        live=self.endpoints()
        assert live.keys()==self.initial.keys() and live[self.worker][1]!=uid and live[self.app]==self.initial[self.app]
        self.order([live[self.worker][2],self.ip])
        print("New meter UID rejoined, original Service retained",flush=True)

    def finish(self,role="functions"):
        deadline=time.monotonic()+390
        while not self.ready(1,role):
            if time.monotonic()>deadline:
                raise RuntimeError("scale-down timeout")
            time.sleep(12)
        assert any(event["reason"]=="SuccessfulRescale" and event["involvedObject"]["name"]=="shop-"+role
                   and "New size: 1;" in event["message"] for event in self.get("events")["items"])
        assert self.journal.read()==self.root and self.get(self.config)==self.original
        assert self.get("deployment/shop-functions")["spec"]["template"]==self.template
        assert self.signal()==0 and self.endpoints().keys()==self.hosts.keys()
        self.apply(scaling.DEFAULT)
        scaling.stable_writer(self.a,self.call,self.root)
        print(f"PASS: {role} 1 -> 2 -> 1, template, source, writer and synchronous streams verified")

    def rest(self):
        url="http://"+self.ip+":3000/"
        v3_smoke.lab.docker("exec",self.app,"sh","-ec",
            'for i in $(seq 1 180); do wget -q -T 2 -O /dev/null "$1"; sleep .35; done',"_",url,timeout=100)
        v3_smoke.lab.wait(lambda:self.ready(2,"rest"),seconds=45)
        assert any(event["reason"]=="SuccessfulRescale" and event["involvedObject"]["name"]=="shop-rest"
                   and "sbi_rest_rps" in event["message"] for event in self.get("events")["items"])

    def load(self):
        from concurrent.futures import ThreadPoolExecutor
        with ThreadPoolExecutor(1) as pool:
            sent=pool.submit(self.order,[row[2] for row in self.initial.values()],7)
            time.sleep(7)
            assert self.signal()==2
            sent.result()
        v3_smoke.lab.wait(lambda:self.ready(2),seconds=45)
        assert any(event["reason"]=="SuccessfulRescale" and event["involvedObject"]["name"]=="shop-functions"
                   and "sbi_functions_active" in event["message"] for event in self.get("events")["items"])
        print("Functions scaled to 2 on concurrent authenticated orders",flush=True)


def verify(call,args,journal,*,rest=False):
    drill=Drill(call,args,journal)
    drill.setup()
    time.sleep(24)
    drill.begin(rest)
    if rest:
        drill.rest()
        return drill.finish("rest")
    drill.load()
    drill.failure()
    drill.finish()


def verify_network(call,args,journal):
    import standard_gateway
    import v3_isolation_probe
    drill=Drill(call,args,journal)
    drill.setup(isolate=True)
    pod=drill.get("deployment/shop-storage")["spec"]["template"]["spec"]["containers"][0]
    anon, = [e for e in pod["env"] if e["name"]=="ANON_KEY"]
    client=dict(apiVersion="v1",kind="Pod",metadata=dict(name="gateway-check",namespace="lab",
                labels={standard_gateway.LABEL:drill.a.operation+"-a"}),
                spec=dict(nodeName=drill.app,automountServiceAccountToken=False,restartPolicy="Never",
                containers=[dict(name="client",image=pod["image"],imagePullPolicy="Never",env=[anon],
                                 command=["node","-e","setTimeout(()=>{},120000)"])]))
    call("create","-f","-",body=json.dumps(client).encode())
    call("wait","pod/gateway-check","--for=condition=Ready","--timeout=60s")
    drill.svc=drill.get("service/shop-demand")
    ip=drill.svc["spec"]["clusterIP"]
    assert drill.endpoints().keys()==drill.hosts.keys()
    drill.order([ip],source="pod/gateway-check")
    assert v3_isolation_probe.sockets(call,[(ip,3000),(ip,9000)],"pod/gateway-check")==[True,True]
    assert v3_isolation_probe.sockets(call,[(ip,3000),(ip,9000)])==[False,False]
    # APIService availability precedes the first complete peer sample.
    deadline=time.monotonic()+30
    while True:
        try:
            assert drill.signal()==0
            break
        except RuntimeError as error:
            if time.monotonic()>=deadline or "ServiceUnavailable" not in str(error):
                raise
            time.sleep(2)
    live=demand_adapter.policy_inventory(call,drill.a)
    assert all(live[k]==v for k,v in drill.baseline.items())
    assert drill.get(drill.config)==drill.original and journal.read()==drill.root
    scaling.stable_writer(drill.a,call,drill.root)
    print("PASS: isolated gateway order, denied non-gateway, metrics and unchanged policies")


if __name__=="__main__":
    import argparse
    from functools import partial
    parser=argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--rest",action="store_true",help="Run only the previous REST cycle")
    parser.add_argument("--isolate",action="store_true",help="Only exercise isolated metering")
    opts=parser.parse_args()
    if opts.isolate:
        run(verify_network,isolate=True)
    else:
        run(partial(verify,rest=opts.rest))
