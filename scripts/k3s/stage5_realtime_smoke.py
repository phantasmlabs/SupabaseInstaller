"""Disposable V3 mixed-pair experiment only. No host kubeconfig or production entry point."""
from copy import deepcopy
import ipaddress
import json
from pathlib import Path
import re
import secrets
import subprocess
import tempfile

import core_pg
from compute import require
import elastic_services
import mixed_capacity as mc
import mixed_capacity_smoke as mixed
import p8_control as lab
import starter_manager_smoke
import v3
import v3_dual
import v3_smoke


def issue(ips):
    with tempfile.TemporaryDirectory() as tmp:
        root=Path(tmp)
        def ssl(*args):
            subprocess.run(["openssl",*args],cwd=root,check=True,stderr=subprocess.DEVNULL)
        ssl("req","-x509","-newkey","rsa:2048","-nodes","-days","1","-subj","/CN=rt-lab",
            "-addext","basicConstraints=critical,CA:TRUE","-keyout","ca.key","-out","ca.crt")
        for ip in ips:
            ssl("req","-new","-newkey","rsa:2048","-nodes","-subj","/CN="+ip,"-keyout","node.key","-out","req")
            (root/"ext").write_text("basicConstraints=CA:FALSE\nextendedKeyUsage=serverAuth,clientAuth\nsubjectAltName=IP:"+ip+",DNS:"+ip+"\n")
            ssl("x509","-req","-in","req","-CA","ca.crt","-CAkey","ca.key","-CAcreateserial",
                "-days","1","-extfile","ext","-out","node.crt")
            yield {f:(root/f).read_bytes() for f in ("ca.crt","node.crt","node.key")}


TLS = """[
{server,[{certfile,"/tmp/rt/node.crt"},{keyfile,"/tmp/rt/node.key"},{cacertfile,"/tmp/rt/ca.crt"},
         {verify,verify_peer},{fail_if_no_peer_cert,true}]},
{client,[{certfile,"/tmp/rt/node.crt"},{keyfile,"/tmp/rt/node.key"},{cacertfile,"/tmp/rt/ca.crt"},
         {verify,verify_peer}]}].
"""


class Experiment:
    def __init__(self,call,args,record):
        a,b=args.database_node,args.replica_node[0]
        require(re.fullmatch("sbi-v3-[0-9a-f]{8}-db",a) and b==a[:-2]+"b"
                and args.namespace==record["namespace"]=="lab" and args.name==record["name"]=="shop"
                and args.project_origin=="https://app.example.test" and v3_dual._nodes(record)==[a,b]
                and not record["identity"]["witness"],"isolated mixed lab only")
        v3_dual._writer(call,record)
        mc.exclusive(call,record)
        self.call,self.record=call,record
        self.dep=v3_dual.owned(call,record,"deployment","shop-realtime")
        spec=self.dep["spec"]
        require(spec["replicas"]==1 and spec["strategy"]["type"]=="Recreate"
                and spec["template"]["spec"]["nodeName"]==a,"unexpected singleton")
        self.names=["rt-lab-a","rt-lab-b"]
        self.nodes=[a,b]
        self.ips=[]
        # libcluster_postgres uses the cookie as a PostgreSQL channel (<=63 bytes).
        self.cookie=secrets.token_urlsafe(32)
        self.original=call("exec","deployment/shop-pg","-c","postgres","--","cat","/tmp/v3-hba")
        self.rule=v3.client_rules(record["identity"])[-1].encode()
        require(self.original.splitlines().count(self.rule)==1 and self.sql("show hba_file")=="/tmp/v3-hba",
                "unexpected lab database access rules")

    def sql(self,query):
        return core_pg.sql(self.call,"shop-pg","supabase_admin",query)

    def spawn(self):
        for name,node in zip(self.names,self.nodes):
            pod=deepcopy(self.dep["spec"]["template"]["spec"])
            pod["nodeName"]=node
            c,=pod["containers"]
            require(c["image"]==elastic_services.IMAGES["realtime"],"unexpected Realtime image")
            c["command"]=["sh","-ec",'''umask 077
mkdir /tmp/rt
while [ ! -e /tmp/rt/go ];do sleep 1;done
export RELEASE_COOKIE=$(cat /tmp/rt/cookie)
exec /usr/bin/tini -s -g -- /app/bin/server''']
            env=dict(ERL_AFLAGS="-proto_dist inet_tls -ssl_dist_optfile /tmp/rt/tls.conf +S 2",
                     REGION="us-east-1",REGION_MAPPING='{"us-east-1":"us-east-1"}',
                     SEED_SELF_HOST="false",CLUSTER_STRATEGIES="POSTGRES",GEN_RPC_SSL_SERVER_PORT="6369",
                     GEN_RPC_CERTFILE="/tmp/rt/node.crt",GEN_RPC_KEYFILE="/tmp/rt/node.key",
                     GEN_RPC_CACERTFILE="/tmp/rt/ca.crt",DB_POOL_SIZE="3")
            c["env"]=[e for e in c["env"] if e["name"] not in env]+[dict(name=k,value=v) for k,v in env.items()]
            c["env"].append(dict(name="POD_IP",valueFrom=dict(fieldRef=dict(fieldPath="status.podIP"))))
            obj=dict(apiVersion="v1",kind="Pod",metadata=dict(name=name,namespace="lab"),spec=pod)
            self.call("create","-f","-",body=json.dumps(obj).encode())
            self.call("wait","pod/"+name,"--for=jsonpath={.status.phase}=Running","--timeout=45s")
            live=json.loads(self.call("get","pod/"+name,"-o","json"))
            addr=ipaddress.IPv4Address(live["status"]["podIP"])
            require(addr.is_private and live["spec"]["nodeName"]==node,"wrong Realtime seat")
            self.ips.append(str(addr))
        require(len(set(self.ips))==2,"overlapping seats")
        self.credentials()

    def credentials(self):
        for name,files in zip(self.names,issue(self.ips)):
            for filename,data in dict(files,cookie=self.cookie.encode(),**{"tls.conf":TLS.encode()}).items():
                self.call("exec","-i",name,"--","sh","-ec","umask 077;cat >/tmp/rt/"+filename,body=data)

    def rules(self,before,after):
        self.call("exec","-i","deployment/shop-pg","-c","postgres","--","sh","-ec",
                  'test "$(cat /tmp/v3-hba)" = "$1"; umask 077;cat >/tmp/rt-hba;mv /tmp/rt-hba /tmp/v3-hba',
                  "lab",before.decode().strip(),body=after)
        require(self.sql("select pg_reload_conf()")=="t" and self.sql(
            "select count(*) from pg_hba_file_rules where error is not null")=="0","HBA validation failed")

    def start(self):
        require(self.sql("select count(*) from pg_replication_slots where slot_type='logical' and not temporary")=="0",
                "unexpected persistent logical slot")
        self.spawn()
        v3_dual._patch(self.call,self.record,self.dep,dict(self.dep["spec"],replicas=0))
        self.call("wait","--for=delete","pod","-l","sbi-v3-app=shop-realtime","--timeout=60s")
        self.activate(self.original)

    def activate(self,prior):
        self.pinned=self.original.replace(self.rule,b"\n".join(
            ("hostssl postgres supabase_admin "+ip+"/32 scram-sha-256").encode() for ip in self.ips))
        self.rules(prior,self.pinned)
        for n in self.names:
            self.call("exec",n,"--","touch","/tmp/rt/go")
        self.ready()

    def ready(self):
        for n in self.names:
            self.call("wait","pod/"+n,"--for=condition=Ready","--timeout=60s")
        lab.wait(lambda:self.sql("select count(distinct application_name) from pg_stat_activity where application_name like 'cluster_node_%'")=="2",30)
        for name,peer in zip(self.names,reversed(self.ips)):
            marker=("Node realtime@"+peer+" has joined the cluster").encode()
            lab.wait(lambda:marker in self.call("logs",name,"--tail=250"),30)
        print("Two PostgreSQL discovery sessions ready",flush=True)

    def seed(self):
        self.sql("""CREATE TABLE public.stage5_events(id integer primary key);
        ALTER TABLE public.stage5_events ENABLE ROW LEVEL SECURITY;
        GRANT INSERT,SELECT ON public.stage5_events TO authenticated;
        CREATE POLICY own ON public.stage5_events TO authenticated USING (auth.uid() IS NOT NULL);
        ALTER PUBLICATION supabase_realtime ADD TABLE public.stage5_events;
        CREATE POLICY members ON realtime.messages TO authenticated
          USING (realtime.topic()='members') WITH CHECK (realtime.topic()='members');
        NOTIFY pgrst,'reload schema';""")

        self.call("rollout","restart","deployment/shop-rest")
        self.call("rollout","status","deployment/shop-rest","--timeout=90s")

    def probe(self,session,event,mode="normal"):
        rest=v3_dual.owned(self.call,self.record,"service","shop-rest")["spec"]["clusterIP"]
        payload=dict(ips=self.ips,token=session["access"],id=event,mode=mode,rest=rest)
        script=Path(__file__).with_name("stage5_probe.cjs").read_text()
        result=json.loads(self.call("exec","-i","deployment/shop-storage","--","node","-e",script,
                                    body=json.dumps(payload).encode(),timeout=80))
        require("failed" not in result,"Realtime probe failed: "+result.get("failed",""))
        if mode in ("normal","recover"):
            require(result["presence"] and result["broadcast"] and result["changes"]==2
                    and result["duplicates"]==[0,0],"cross-seat delivery mismatch")
        if mode=="revoked":
            require(result==dict(denied=True),"private channel still authorized")
        print("Realtime",result,flush=True)
        return result

    def evidence(self):
        require(self.sql("select external_id from _realtime.tenants")=="realtime-dev","tenant conflict")
        require(self.sql("""select count(*)=6 and count(distinct client_addr)=2 and bool_and(ssl)
            from pg_stat_activity join pg_stat_ssl using(pid) where application_name='supabase_mt_realtime'""")=="t",
            "unexpected Realtime pools")
        rows=self.sql("""select slot_name,plugin,active,pg_wal_lsn_diff(pg_current_wal_lsn(),confirmed_flush_lsn)
            from pg_replication_slots where slot_type='logical' order by slot_name""").splitlines()
        expected={"supabase_realtime_messages_replication_slot_":"pgoutput",
                  "supabase_realtime_replication_slot_":"wal2json"}
        require(len(rows)==2,"unexpected logical slot count")
        for row in rows:
            name,plugin,active,lag=row.split("|")
            require(expected.pop(name,None)==plugin and active=="t" and int(lag)<1048576,
                    "CDC ownership or lag conflict")
        print("One tenant, two TLS pools and one active owner per logical slot",flush=True)

    def partition(self,session):
        # Only the two disposable Pod IPs. Do not partition either K3s voter or PostgreSQL.
        a,b=self.ips
        rule=["FORWARD","-s",a+"/32","-d",b+"/32","-p","tcp","-j","REJECT","--reject-with","tcp-reset"]
        def iptables(action):
            lab.docker("exec",self.nodes[0],"iptables","-w","3",action,*rule)
        iptables("-I")
        try:
            self.sql("INSERT INTO stage5_events VALUES (503) ON CONFLICT(id) DO NOTHING")
            self.probe(session,503,"gap")
            counters=lab.docker("exec",self.nodes[0],"iptables","-L","FORWARD","-nvx")
            require(any(a in row and b in row and "REJECT" in row and int(row.split()[0])>0
                        for row in counters.splitlines()),"partition not observed")
        finally:
            iptables("-D")
        print("Test peer link restored",flush=True)

    def restart_peer(self):
        name=self.names[1]
        def current():
            pod=json.loads(self.call("get","pod/"+name,"-o","json"))
            require(pod["status"]["podIP"]==self.ips[1] and pod["spec"]["nodeName"]==self.nodes[1],
                    "peer identity changed")
            return pod["status"]["containerStatuses"][0]
        before=current()
        files={f:self.call("exec",name,"--","cat","/tmp/rt/"+f) for f in
               ("ca.crt","node.key","node.crt","tls.conf","cookie")}
        self.call("exec",name,"--","sh","-ec","test $(cat /proc/1/comm) = tini; kill -TERM 1")
        def restarted():
            c=current()
            return c["restartCount"]==before["restartCount"]+1 and "running" in c["state"]
        lab.wait(restarted,60)
        for f,data in files.items():
            self.call("exec","-i",name,"--","sh","-ec","umask 077;cat >/tmp/rt/"+f,body=data)
        self.call("exec",name,"--","touch","/tmp/rt/go")
        self.ready()

    def restore(self):
        import v3_apps
        # Probes are closed and neither seat has a Service accepting new clients.
        def singleton():
            dep=v3_dual.owned(self.call,self.record,"deployment","shop-realtime")
            require(dep["metadata"]["uid"]==self.dep["metadata"]["uid"] and
                    dep["spec"]==dict(self.dep["spec"],replicas=0),"singleton changed")
            return dep
        singleton()
        owner=self.sql("""select host(a.client_addr) from pg_replication_slots s
            join pg_stat_activity a on a.pid=s.active_pid where s.plugin='wal2json' and s.temporary""")
        require(owner in self.ips,"unknown CDC owner")
        last=self.ips.index(owner)
        for i in (1-last,last):
            name=self.names[i]
            pod=json.loads(self.call("get","pod/"+name,"-o","json"))
            require(pod["status"]["podIP"]==self.ips[i] and pod["spec"]["nodeName"]==self.nodes[i]
                    and pod["spec"]["containers"][0]["image"]==elastic_services.IMAGES["realtime"],
                    "experimental seat changed")
            self.call("delete","pod/"+name,"--timeout=60s")
            if i!=last:
                require(self.sql("select external_id from _realtime.tenants")=="realtime-dev"
                        and self.sql("""select host(a.client_addr) from pg_replication_slots s
                            join pg_stat_activity a on a.pid=s.active_pid
                            where s.plugin='wal2json' and s.temporary""")==owner,
                        "ambiguous tenant or CDC")
        lab.wait(lambda:self.sql("select count(*) from pg_replication_slots where slot_type='logical'")=="0",30)
        self.rules(self.pinned,self.original)
        v3_dual._writer(self.call,self.record)
        v3_dual._patch(self.call,self.record,singleton(),self.dep["spec"])
        self.call("rollout","status","deployment/shop-realtime","--timeout=90s")
        v3_apps.wait_tenant(self.call,"shop")
        print("Restored writer-bound singleton; experiment slots released",flush=True)


class Complete(Exception):
    """Stop the disposable harness before its unrelated witness/failover drill."""


def observe(stage,call,args,record):
    import project_services
    import v3_archive
    import v3_dual_smoke
    import v3_recovery

    require(stage=="pair","unexpected lab stage")
    def real(obj):
        return mixed.measure(obj["metadata"]["name"])
    both=["auth","storage"]
    require(mc.tick(call,record,mc.Policy(dict(auth=2,storage=2)),sample=real)==both,"fixed placement")
    session=v3_dual_smoke.verify(call,args,record)
    exp=Experiment(call,args,record)
    exp.seed()
    exp.start()
    exp.probe(session,502)
    exp.evidence()
    exp.partition(session)
    exp.evidence()
    exp.restart_peer()
    exp.probe(session,504,"recover")
    exp.evidence()
    exp.sql("ALTER POLICY members ON realtime.messages USING (false) WITH CHECK (false)")
    exp.probe(session,505,"revoked")
    exp.restore()

    policy=mc.Policy()
    def pressure(obj):
        return 2,1.95 if obj["metadata"]["name"]==args.replica_node[0] else .2,950
    for expected in (both,["auth"]):
        require(mc.tick(call,record,policy,sample=pressure)==expected,"pressure plan")
    require(mc.tick(call,record,policy,sample=real)==["auth"] and policy.reason=="cooldown","cooldown")
    policy.blocked_until=0  # lab only, no two-minute idle wait
    require(mc.tick(call,record,policy,sample=real)==both,"automatic recovery")
    v3_dual_smoke.verify(call,args,record,session)
    require(exp.sql("select id from stage5_events order by id").splitlines()==["502","503","504"]
            and exp.sql("select count(*) from starter_orders")=="101","missing events or orders")
    with tempfile.TemporaryDirectory() as temp:
        root=Path(temp).resolve()
        proof=v3_recovery.create(call,record,root)
        require(proof["end"] and v3_archive.verify(root/proof["ref"],proof["meta"])["baseSHA256"]==
                proof["archive"]["baseSHA256"],"backup verification failed")
        project_services.verify_db(call,record)
    print("Mixed placement, session, objects, events, recovery and upgrade prechecks passed",flush=True)
    raise Complete()


def run(call,args,journal,join):
    try:
        starter_manager_smoke.verify(call,args,journal,join,observe=observe)
    except Complete:
        return
    raise ValueError("mixed lab not reached")


if __name__=="__main__":
    v3_smoke.run(run,evolving=True,starter=True,mixed_mib=3072,version=lab.NEW,ssh_hosts={})
