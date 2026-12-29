"""Live positive and negative controls, only for v3_isolation_smoke."""
import json
import time

from compute import require
import core_pg
import p8_control as lab
import v3_isolation as net
import v3_metrics
from v3_fault_smoke import verify_database


def audit(call,r):
    from v3_isolation_smoke import ReadUnavailable
    try:
        return net.audit(call,r)
    except ReadUnavailable:
        # Restart from cluster, namespace and key checks, with no cached proof.
        time.sleep(2)
        return net.audit(call,r)


def services(call):
    return {s["metadata"]["name"]:s["spec"]["clusterIP"] for s in net.items(call,"services")}


def sockets(call,targets,source='deployment/shop-storage'):
    # Transport/exec errors are never counted as a successful denial.
    script = """
    const net=require('net');
    Promise.all(JSON.parse(process.argv[1]).map(([host,port])=>new Promise(resolve=>{
      const socket=net.connect({host,port});
      const done=x=>{socket.destroy(); resolve(x)};
      socket.setTimeout(1600);
      socket.once('connect',()=>done(true));
      socket.once('timeout',()=>done(false));
      socket.once('error',e=>done(['ECONNREFUSED','EHOSTUNREACH','ETIMEDOUT','EACCES'].includes(e.code)?false:e.code));
    }))).then(r=>console.log(JSON.stringify(r)))
    """
    return json.loads(call("exec",source,"--","node","-e",script,json.dumps(targets)))


def prepare(call,r):
    storage = audit(call,r)
    net.inventory(call,r,entry_ready=False)
    created = {}
    net.reconcile_inventory(call,r,created)
    pg = services(call)["shop-pg"]
    ports = [(pg,5432),(pg,6432),(pg,9187)]
    require(sockets(call,ports)==[True]*3,"missing baseline")
    # Only database rules are used here; the external client is created later.
    database = net.profile(r,"192.0.2.1",storage)["database"]
    net.stage(call,r,database,created)
    lab.wait(lambda:sockets(call,ports)==[False,True,False],30)
    require(audit(call,r)==storage,"Storage changed")
    print("CNI enforced: Storage -> pool only, direct SQL and exporter blocked",flush=True)
    return created,storage,database


def access(call,subject,verb,resource,name,expected):
    ns = "lab"
    user = "system:serviceaccount:"+ns+":"+subject
    attrs = dict(namespace=ns,resource=resource,verb=verb,name=name,
                 group="coordination.k8s.io" if resource=="leases" else "")
    body = dict(apiVersion="authorization.k8s.io/v1",kind="SubjectAccessReview",
                spec=dict(user=user,groups=["system:authenticated","system:serviceaccounts",
                          "system:serviceaccounts:"+ns],resourceAttributes=attrs))
    status = json.loads(call("create","-f","-","-o","json",body=json.dumps(body).encode()))["status"]
    require(not status.get("evaluationError") and status["allowed"] is expected,"RBAC mismatch")


def controls(call,r):
    for server in (r["identity"]["db"],*r["identity"]["replicas"]):
        status = lab.docker("exec",server["name"],"k3s","secrets-encrypt","status")
        require("Encryption Status: Enabled" in status and "All hashes match" in status
                and "Current Rotation Stage: start" in status,
                "server encryption not confirmed")
    for sa in ("default","shop-vip"):
        access(call,sa,"get","secrets","shop-pg-keys",False)
        access(call,sa,"create","pods","unauthorized",False)
        access(call,sa,"patch","leases","shop-vip",sa=="shop-vip")
        access(call,sa,"patch","leases","other",False)


def routes(client,vip):
    codes = {}
    for path in ("auth/v1/health","functions/v1/health","storage/v1/status"):
        result = lab.docker("exec",client,"curl","--silent","--max-time","6","--cacert","/tmp/crt",
                            "--resolve","shop.test:443:"+vip,"-H","@/tmp/auth","-o","/dev/null",
                            "-w","%{http_code}","https://shop.test/"+path)
        require(result in ("200","204"),path+" returned "+result)
        codes[path] = result
    return codes


def unauthorized(call,r,targets):
    # A new, unlabelled Pod cannot rely on having no matching application rule.
    pod = dict(apiVersion="v1",kind="Pod",metadata=dict(generateName="untrusted-",namespace="lab"),
               spec=dict(automountServiceAccountToken=False,enableServiceLinks=False,restartPolicy="Never",
                         nodeName=r["identity"]["db"]["name"],activeDeadlineSeconds=60,
                         containers=[dict(name="client",image=v3_metrics.IMAGE,imagePullPolicy="Never",
                             command=["node","-e","setTimeout(()=>{},55000)"],
                             securityContext=dict(allowPrivilegeEscalation=False,runAsUser=1000,
                                                  capabilities=dict(drop=["ALL"])))]))
    meta = json.loads(call("create","-f","-","-o","json",body=json.dumps(pod).encode()))["metadata"]
    ref = "pod/"+meta["name"]
    call("wait",ref,"--for=condition=Ready","--timeout=35s")
    require(json.loads(call("get",ref,"-o","json"))["metadata"]["uid"]==meta["uid"],"probe replaced")
    denied = sockets(call,targets,ref)
    require(denied==[False]*len(targets),"unauthorized connection "+str(denied))
    options = dict(apiVersion="v1",kind="DeleteOptions",preconditions=dict(uid=meta["uid"]),gracePeriodSeconds=0)
    call("delete","--raw","/api/v1/namespaces/lab/pods/"+meta["name"],"-f","-",body=json.dumps(options).encode())
    call("wait","--for=delete",ref,"--timeout=30s")


def verify(plan,call,record,root,client,vip,probe):
    created,storage,database = plan
    r = record["evolution"]["ha"]
    ip = lab.docker("inspect","--format","{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}",client)
    require(audit(call,r)==storage,"Storage changed")
    batches = net.profile(r,ip,storage)
    require(batches["database"]==database,"database rules changed")
    inventory = net.inventory(call,r,entry_ready=True)
    controls(call,r)
    baseline = routes(client,vip)
    svc = services(call)
    pg = svc["shop-pg"]
    node = r["identity"]["replicas"][0]["ip"]
    targets = [(pg,5432),(pg,6432),(pg,9187),(svc["shop-rest"],3000),
               (svc["shop-functions"],9000),(svc["shop-db-prom"],9090),(node,6443),storage]
    initial = sockets(call,targets)
    require(initial==[False,True,False,True,True,True,True,True],"unexpected baseline "+str(initial))
    print("verified VIP RBAC, Secrets encryption, TLS, cross-node baseline",flush=True)
    for name in ("entry","apps","edge","monitor","control"):
        require(net.inventory(call,r,entry_ready=True)==inventory,"deployment identity changed")
        require(audit(call,r)==storage,"database or Storage drift")
        net.stage(call,r,batches[name],created)
        time.sleep(2)
        require(probe(),"external REST unavailable")
        require(routes(client,vip)==baseline,"health response changed")
        print("protected",name,flush=True)
    unauthorized(call,r,targets)
    actual = sockets(call,targets)
    require(actual==[False,True,False,True,False,False,False,True],"wrong paths "+str(actual))
    # Resolve a real service name which the offline database host alias cannot supply.
    require(sockets(call,[("shop-rest.lab.svc.cluster.local",3000)])==[True],"CoreDNS unreachable")
    v3_metrics.wait_ready(call,"shop")
    verify_database(call,r,102)
    writer = r["database"]["failover"]["primary"]
    core_pg.sql(call,writer,"supabase_admin","INSERT INTO starter_orders VALUES (103)")
    verify_database(call,r,103)
    from v3_fault_entry import read
    require(json.loads(read(client,vip))==[dict(id=103)],"missing committed row")
    print("DNS, allowed and denied paths, metrics, synchronous write and external read verified",flush=True)
    net.rollback(call,r,created)
    lab.wait(lambda:sockets(call,targets)==[True]*len(targets),30)
    require(net.inventory(call,r,entry_ready=True)==inventory and json.loads(read(client,vip))==[dict(id=103)],
            "rollback changed workload or data")
    verify_database(call,r,103)
    print("isolation rollback verified",flush=True)
    # Compare a fresh operator preview against the exercised policies. Only the
    # fixture creates the controller. Preview itself may not elect or reconcile.
    import starter_controller
    binding = starter_controller.bootstrap(call,r)
    member = starter_controller.Member(call,binding,r["identity"]["db"]["name"])
    require(member.elect(),"controller not elected")
    preview = net.preview(call,dict(record,pairedController=binding),ip,{})
    require(preview["batches"]==batches and preview["deployments"]==inventory,"audit drift")
    print("read-only operator preview matches all six batches",flush=True)
