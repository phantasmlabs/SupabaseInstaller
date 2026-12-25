"""Only called from the disposable, authenticated V3 failure rehearsal."""
import json

from compute import require
import core_pg
import p8_control as lab
import standard_entry
import standard_gateway
import standard_vip
import starter_evolve
from v3_fault_smoke import scale, verify_database


def read(client,vip):
    return lab.docker("exec",client,"curl","--silent","--fail","--max-time","5","--cacert","/tmp/crt",
                      "--resolve","shop.test:443:"+vip,"-H","@/tmp/auth",
                      "https://shop.test/rest/v1/starter_orders?order=id.desc&limit=1")


def converged(call,record,inside):
    # A successful request to B is possible before HAProxy has marked A down.
    # Require every proxy to report >0 but <2 healthy gateways before writing.
    pods = json.loads(call("get","pods","-l",standard_entry.ENTRY+"="+record["operation"],"-o","json"))["items"]
    slots = {}
    for pod in pods:
        meta = pod["metadata"]
        slot = meta["labels"][standard_entry.SLOT]
        require(slot in ("a","b","c") and slot not in slots and not meta.get("deletionTimestamp")
                and meta["annotations"][standard_entry.OWNER]==record["operation"],"unexpected proxy identity")
        slots[slot] = pod["status"]["podIP"]
    require(set(slots)==set("abc"),"incomplete proxy inventory")
    for ip in slots.values():
        def status(path):
            return lab.docker("exec",inside,"curl","--silent","--max-time","3","-o","/dev/null",
                              "-w","%{http_code}","http://"+ip+":8404/"+path)
        if status("paired")!="503" or status("ready")!="200":
            return False
    return True


def exercise(call,record,faults,root,client,inside,vip,probe):
    r = record["evolution"]["ha"]
    starter_evolve.guard(call,r["identity"],r["operation"])
    starter_evolve.live_witness(call,r["identity"])
    def outside():
        return standard_vip.status(call,record,vip)["phase"]=="ready" and probe(vip)
    lab.wait(outside,100)
    faults.event("external-read",orders=102)
    name = record["name"]+"-gateway-a"
    gateway = standard_gateway.owned(call,record,"deployment",name)
    uid = gateway["metadata"]["uid"]
    require(gateway["spec"]["template"]["spec"]["nodeName"]==r["identity"]["db"]["name"],
            "unexpected gateway placement")
    writer = verify_database(call,r,102)
    core_pg.sql(call,r["database"]["failover"]["primary"],"supabase_admin",
                "GRANT INSERT, SELECT ON public.starter_orders TO service_role")
    scale(call,record,name,uid,1,0)
    faults.event("gateway-stopped",uid=uid)
    try:
        def serving():
            dep = standard_gateway.owned(call,record,"deployment",name)
            require(dep["metadata"]["uid"]==uid and dep["spec"]["replicas"]==0,"gateway changed")
            return not dep.get("status",{}).get("replicas") and converged(call,record,inside) and probe(vip,"b")
        lab.wait(serving,60)
        faults.event("gateway-b-serving",orders=102)
        # Never retry an ambiguous write. The private fixture key never enters argv or logs.
        (root/"write").write_text("apikey: "+standard_gateway.legacy_keys(call,record)[1]+"\n")
        lab.docker("cp",str(root/"write"),client+":/tmp/write")
        result = lab.docker("exec",client,"curl","--silent","--max-time","10","--cacert","/tmp/crt",
            "--resolve","shop.test:443:"+vip,"-H","@/tmp/write","-H","Content-Type: application/json",
            "--data",'{"id":103}',"-o","/dev/null","-w","%{http_code}","https://shop.test/rest/v1/starter_orders")
        faults.event("external-write-status",status=result)
        require(result=="201" and json.loads(read(client,vip))==[dict(id=103)],"external write not confirmed")
        faults.event("external-write-read",orders=103)
    finally:
        scale(call,record,name,uid,0,1)
    lab.wait(lambda:standard_entry.status(call,record)["phase"]=="ready",120)
    require(json.loads(read(client,vip))==[dict(id=103)] and verify_database(call,r,103)==writer,
            "gateway recovery changed data or primary")
    faults.event("gateway-restored",uid=uid,orders=103)


def final(call,record,faults,client,vip):
    lab.wait(lambda:standard_entry.status(call,record)["phase"]=="ready" and
             standard_vip.status(call,record,vip)["phase"]=="ready",120)
    require(json.loads(read(client,vip))==[dict(id=103)],"external transaction missing")
    writer = verify_database(call,record["evolution"]["ha"],103)
    faults.event("external-recovery-read",writer=writer,orders=103)
