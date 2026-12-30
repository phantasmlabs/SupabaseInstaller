"""P5 adapter for a dedicated, disposable lab/shop V3 installation on owned hosts."""
from concurrent.futures import ThreadPoolExecutor
import json
from pathlib import Path
import re
import time
from types import SimpleNamespace

import checkpoint
from compute import require
import core_pg
import release
import v3_evolve
import v3_reads
import v3_recovery
import v3_route


def ready_nodes(nodes, expected):
    require(len(nodes)==len(expected) and
            {n["metadata"]["name"]:n["metadata"]["uid"] for n in nodes}==
            {n["name"]:n["uid"] for n in expected},"node identity changed")
    for node in nodes:
        require(not node["metadata"].get("deletionTimestamp") and
                any(c["type"]=="Ready" and c["status"]=="True"
                    for c in node.get("status",{}).get("conditions",[])),
                "P5 requires ready nodes")


class Target:
    def __init__(self, config, tables):
        require(set(config)=={"kubeconfig","state","cluster","operation","meter","meterUID","writerDisk"},
                "expected explicit P5 cluster, operation, load node and writer disk")
        self.state=Path(config["state"])
        self.kubeconfig=config["kubeconfig"]
        self.call=release.kubectl(self.kubeconfig,"lab")
        self.disk=config["writerDisk"]
        require(self.state.is_absolute() and re.fullmatch(r"[a-zA-Z0-9_-]+",self.disk),
                "absolute state and a Linux block device name required")
        self.record=v3_recovery.snapshot(self.state)
        r=self.record
        layout=r["identity"]
        require((r["namespace"],r["name"],r["operation"],layout["cluster"])==
                ("lab","shop",config["operation"],config["cluster"])
                and layout["readPolicy"]==v3_reads.policy(dict(eventualTables=tables))
                and len(layout["replicas"])==2 and 1<=len(layout["readers"])<=5,
                "expected isolated lab/shop with only the P5 catalog allowed")
        self.members=[layout["db"],layout["app"],*layout["replicas"],*layout["readers"],
                      dict(name=config["meter"],uid=config["meterUID"])]
        for key in ("uid","name"):
            require(len(set(n[key] for n in self.members))==len(self.members),"dedicated load node required")
        self.args=SimpleNamespace(target=self,application_node=layout["app"]["name"],
            database_node=layout["db"]["name"],replica_node=[n["name"] for n in layout["replicas"]],
            reader_node=[n["name"] for n in layout["readers"]],meter_node=config["meter"])
        self.writer=r["database"]["failover"]["primary"]
        self.load_uid=None
        self.guard()
        self.check_idle()
        require(not self.call("get","pod/shop-load","--ignore-not-found","-o","name").strip(),
                "load pod already exists")
        require(core_pg.sql(self.call,self.writer,"supabase_admin","""
          SELECT NOT EXISTS(SELECT FROM auth.users) AND NOT EXISTS(SELECT FROM storage.objects)
            AND NOT EXISTS(SELECT FROM pg_class WHERE relnamespace='public'::regnamespace
                            AND relkind IN ('r','p','v','m','f'))
            AND NOT EXISTS(SELECT FROM pg_proc WHERE pronamespace='public'::regnamespace
                            AND proname LIKE 'p5%')
        """)=="t","P5 requires a fresh disposable installation without business data")
        self.resources()  # Verify access before creating fixtures.

    def check_idle(self):
        state=self.observe()
        require(not state["members"] and not state["healthy"],"begin with drained readers")
        dep=v3_evolve._get(self.call,self.record,"deployment/shop-read")
        m=dep["metadata"]
        # Check the installed command and allowlist without publishing a lease.
        v3_route.sample(self.call,self.record,{},publish=False,expected_route=(m["uid"],m["generation"]))

    def read(self):
        return self.record

    def create_load(self,pod,seconds):
        pod["spec"].update(restartPolicy="Never",activeDeadlineSeconds=2*sum(seconds)+1800)
        result=json.loads(self.call("create","-f","-","-o","json",body=json.dumps(pod).encode()))
        self.load_uid=result["metadata"]["uid"]
        require(self.load_uid and result["spec"]["nodeName"]==self.args.meter_node,"unexpected load Pod")

    def cleanup(self):
        if self.load_uid:
            options=dict(apiVersion="v1",kind="DeleteOptions",preconditions=dict(uid=self.load_uid))
            self.call("delete","--raw","/api/v1/namespaces/lab/pods/shop-load","-f","-",
                      body=json.dumps(options).encode())
            # A successful DELETE can leave the Pod terminating for its grace period.
            self.call("wait","--for=delete","pod/shop-load","--timeout=90s",timeout=100)
            require(not self.call("get","pod/shop-load","--ignore-not-found","-o","name").strip(),
                    "load Pod still present or replaced")
            self.load_uid=None

    def guard(self):
        r=v3_recovery.snapshot(self.state)
        require(v3_recovery.bind(r)==v3_recovery.bind(self.record) and r["identity"]==self.record["identity"]
                and r["database"]["failover"]["primary"]==self.writer and not r["database"]["failover"]["generation"],
                "P5 project or writer changed")
        v3_recovery.source(self.call,r)
        root=checkpoint.snapshot(self.state)
        require(not root.get("runtimeScaling") and not root.get("runtimeMaintenance")
                and v3_evolve.source_binding(self.call,r)==root["singleBinding"],"stale application bindings")
        for ref in ("deployment/shop-rest","deployment/shop-storage","deployment/shop-db-prom",
                    "deployment/shop-read","service/shop-read"):
            obj=v3_evolve._get(self.call,r,ref)
            if ref=="deployment/shop-rest":
                require(obj["spec"]["replicas"]==1 and not obj["spec"].get("paused"),"unstable REST deployment")
        if self.load_uid:
            pod=json.loads(self.call("get","pod/shop-load","-o","json"))
            require(pod["metadata"]["uid"]==self.load_uid and not pod["metadata"].get("deletionTimestamp"),
                    "load Pod replaced")
        nodes=json.loads(self.call("get",*("node/"+n["name"] for n in self.members),"-o","json"))["items"]
        ready_nodes(nodes,self.members)

    def observe(self):
        # The installed watch is the sole publisher. Never start a second one.
        state=checkpoint.snapshot(self.state/"readers")
        require(state and state["operation"]==self.record["operation"]
                and 0<=time.time()-state["sample"]["time"]<=20,"missing or stale reader watch")
        return state

    def resources(self):
        def usage(node):
            name=node["name"]
            stats=json.loads(self.call("get","--raw=/api/v1/nodes/"+name+"/proxy/stats/summary",
                                       timeout=10))["node"]
            require(stats["nodeName"]==name,"unexpected kubelet response")
            return stats["cpu"]["usageCoreNanoSeconds"]//1000,stats["memory"]["workingSetBytes"]
        with ThreadPoolExecutor(len(self.members)) as pool:
            readings=list(pool.map(usage,self.members))
        raw=self.call("exec","deployment/"+self.writer,"-c","postgres","--","cat","/proc/diskstats")
        device,=[r.split() for r in raw.decode().splitlines() if r.split()[2]==self.disk]
        return dict(cpu=sum(x for x,_ in readings),memory=sum(y for _,y in readings),
                    nodes={n["name"]:[v[0],None] for n,v in zip(self.members,readings)},
                    operations=int(device[3])+int(device[7]),ioMillis=int(device[6])+int(device[10]),
                    disk=int(device[9])*512)
