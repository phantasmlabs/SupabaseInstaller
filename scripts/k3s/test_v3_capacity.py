import copy
import hashlib
import json
import os
import shutil
import sqlite3
import subprocess
import unittest
from unittest.mock import Mock, patch

import v3_capacity as load


class Capacity(unittest.TestCase):
    @unittest.skipUnless(os.environ.get("SBI_V3_TIMEOUT_SMOKE")=="1","local K3s timeout drill")
    def test_k3s_lost_commit_response_and_unsent_order(self):
        import v3_smoke

        def run(call,args,journal):
            # Let the first order commit but lose its reply, and never dispatch
            # the second. Both time out on the unmodified client deadline.
            program=load.CLIENT.replace("const writes=[]", """
const send=global.fetch
let probes=0
global.fetch=async (url,opts)=>{
 if(opts.method!=='POST')return send(url,opts)
 const probe=++probes
 if(probe>2)return send(url,opts)
 if(probe===1){
   const res=await send(url,opts)
   if(!res.ok || await res.json()!==JSON.parse(opts.body).oid)throw Error('commit missing')
 }
 // AbortSignal.timeout alone does not keep an idle Node process alive.
 if(!opts.signal.aborted)await new Promise((done,fail)=>{
   const guard=setTimeout(()=>fail(Error('deadline missing')),5000)
   opts.signal.addEventListener('abort',()=>{clearTimeout(guard);done()},{once:true})
 })
 throw opts.signal.reason
}
const writes=[]""")
            data={}
            with patch.object(load,"CLIENT",program),self.assertRaisesRegex(ValueError,"failed commerce"):
                load.run(call,journal.read(),observation=data)
            print(json.dumps(data),flush=True)
            self.assertEqual(sum(s["failed"] for s in data["stages"]),2)
            self.assertEqual(sum(s["timeouts"] for s in data["stages"]),2)
            outcome=data["settlement"]
            self.assertEqual(outcome["acknowledged"],622)
            self.assertEqual(outcome["unconfirmedCommitted"],1)
            self.assertEqual(outcome["unconfirmedAbsentAtCheck"],1)
        v3_smoke.run(run,bind_images=True)

    def test_failure_reconciles_unknown_ids_and_rechecks_full_audit(self):
        import io
        import uuid
        users=[str(uuid.UUID(hashlib.md5(f"sbi-{i}".encode()).hexdigest())) for i in range(1000)]
        rows=[]
        receipts=[]
        for worker in range(12):
            for i in range(20):
                oid=None
                status="ok"
                if (worker+i)%10>=8:
                    oid=str(uuid.UUID(int=worker*20+i))
                    if worker==0:
                        status="timeout"
                    if worker or i!=9:
                        receipts.append((load.expected_receipt(users,12,0,worker,i,oid),))
                rows.append([0,worker,i,oid,status])
        # Each worker has four buys. Lose three replies and one request.
        found=[row[3] for row in rows if row[4]=="timeout" and row[2]!=9]
        audit=dict(inventory=True,history=100000,orders=47,digest=load.receipt_digest(receipts))
        sql=Mock(side_effect=[json.dumps(found),json.dumps(audit)])
        summary=dict(concurrency=12,rounds=1,requests=240)
        line=json.dumps(dict(table="p5_",requests=rows,stage=summary))
        result=load.reconcile_failure(sql,"p5_",load.failure_batches(io.StringIO(line),"p5_",12))
        self.assertEqual(result["acknowledged"],44)
        self.assertEqual(result["unconfirmedCommitted"],3)
        self.assertEqual(result["unconfirmedAbsentAtCheck"],1)
        self.assertFalse(result["committedById"][rows[9][3]])
        self.assertEqual(sql.call_count,2)
        self.assertNotIn(rows[27][3],sql.call_args_list[0].args[0])
        for error in (dict(orders=46),dict(history=99999),dict(digest="invalid"),dict(inventory=False)):
            with self.subTest(error=error),self.assertRaisesRegex(ValueError,"settlement mismatch"):
                sql=Mock(side_effect=[json.dumps(found),json.dumps(dict(audit,**error))])
                load.reconcile_failure(sql,"p5_",[(12,rows)])
        for truncated in ("",line[:-1],json.dumps(dict(table="p5_",round=0,requests=rows))):
            sql=Mock()
            with self.assertRaises(ValueError):
                load.reconcile_failure(sql,"p5_",load.failure_batches(io.StringIO(truncated),"p5_",12))
            sql.assert_not_called()
        sql=Mock()
        rows[9][3]=rows[8][3]
        with self.assertRaises(sqlite3.IntegrityError):
            load.reconcile_failure(sql,"p5_",[(12,rows)])
        rows[9][3]="bad"
        with self.assertRaises(ValueError):
            load.reconcile_failure(sql,"p5_",[(12,rows)])
        with self.assertRaises(ValueError):
            load.reconcile_failure(sql,"unrelated",[(12,rows)])
        sql.assert_not_called()

    def test_normal_burst_reports_timeout_ledger_without_retry(self):
        import io
        import uuid
        rows=[]
        stages=[]
        for n in (12,48,96):
            for worker in range(n):
                for i in range(20):
                    oid=str(uuid.uuid4()) if (worker+i)%10>=8 else None
                    rows.append([0,worker,i,oid,"timeout"])
            stages.append(dict(concurrency=n,requests=n*20,success=0,failed=n*20,catalog=0,
                               history=0,orders=0,timeouts=n*20))
        call=Mock(side_effect=[json.dumps(dict(spec=dict(clusterIP="10.0.0.1"))),None,None,
                              "true",json.dumps(dict(stages=stages,ledger=rows))])
        journal=dict(name="shop",namespace="lab",database=dict(failover=dict(primary="shop-pg")))
        audit=dict(inventory=True,history=100000,orders=0,digest=None)
        ledger=io.StringIO()
        observation={}
        with patch.object(load.core_pg,"sql",side_effect=["","[]","[]",json.dumps(audit)]) as sql:
            with self.assertRaisesRegex(ValueError,"failed commerce"):
                load.run(call,journal,observation=observation,ledger=ledger)
            self.assertEqual([q.args[-1].split('id IN (')[1].count("'")//2 for q in sql.call_args_list[1:3]],[500,124])
        self.assertEqual(observation["settlement"]["unconfirmedAbsentAtCheck"],624)
        self.assertEqual(sum(len(json.loads(line)["requests"]) for line in ledger.getvalue().splitlines()),3120)
        self.assertEqual(call.call_count,5)
        self.assertEqual(call.call_args_list[-2].args[7],load.READY)
        self.assertEqual(call.call_args_list[-1].args[7],load.CLIENT)

    def test_five_readers_each_withdraw_rejoin_then_fall_back(self):
        import v3_compare
        members=[f"shop-ro-{i}" for i in range(1,6)]
        responses=[]
        probes=[]
        for i in range(5):
            responses.extend((members[:i]+members[i+1:],members))
            probes.extend(("", "paused", f"resumed-{i}" if i else "SKU-1", ""))
        responses.extend(([],members))
        probes.extend(["","paused"]*5+["resumed-5"]*5+[""]*5)
        tick=Mock(side_effect=[dict(healthy=names) for names in responses])
        client=Mock(side_effect=[names or ["primary"] for names in responses])
        with patch.object(v3_compare.core_pg,"sql",side_effect=probes) as sql:
            result=v3_compare.verify_replay(Mock(),Mock(),client,"127.0.0.1",tick,members)
        self.assertEqual([r["paused"] for r in result["individual"]],members)
        for row in result["individual"]:
            self.assertEqual(set(row["serving"]),set(members)-{row["paused"]})
            self.assertEqual(row["rejoined"],members)
        self.assertEqual(result["fallback"],["primary"])
        self.assertEqual(result["rejoined"],members)
        self.assertEqual([c.args[1] for c in sql.call_args_list if "pg_wal_replay_resume" in c.args[-1]],members*2)

    def test_independent_replay_restores_paused_member_on_bad_source(self):
        import v3_compare
        members=["shop-ro-1","shop-ro-2","shop-ro-3"]
        sql=Mock(side_effect=["","paused","SKU-1",""])
        with patch.object(v3_compare.core_pg,"sql",sql),self.assertRaisesRegex(ValueError,"unexpected read sources"):
            v3_compare.verify_replay(Mock(),Mock(),Mock(return_value=members),"127.0.0.1",
                                     Mock(return_value=dict(healthy=members[1:])),members)
        self.assertEqual(sql.call_args.args[1],members[0])
        self.assertIn("pg_wal_replay_resume",sql.call_args.args[-1])

    def test_deny_non_lab(self):
        call=Mock()
        with self.assertRaises(ValueError):
            load.run(call,dict(name="real",namespace="prod"))
        call.assert_not_called()

    def test_never_replace_project_schema(self):
        self.assertNotIn("TRUNCATE",load.SEED)
        self.assertNotIn("OR REPLACE",load.SEED)
        self.assertIn("ENABLE ROW LEVEL SECURITY",load.SEED)
        self.assertIn("RETURNING price INTO STRICT",load.SEED)

    @unittest.skipUnless(shutil.which("node"),"node unavailable")
    def test_real_client_request_mix_and_digest(self):
        stub=r"""
const receipts=[]
global.fetch=async(url,options)=>{
 if(process.argv[2] && (new URL(url).hostname==='127.0.0.2')!==url.includes('p5_products'))throw Error('wrong endpoint')
 const token=options.headers.authorization.split('.')[1]
 const customer=JSON.parse(Buffer.from(token,'base64url')).sub
 const count=(n,item)=>Array.from({length:n},()=>item)
 if(options.method==='POST'){
   const {sku,oid}=JSON.parse(options.body)
   receipts.push(oid+':'+customer+':'+sku+':'+(100+sku%9900))
   return {ok:true,json:async()=>oid}
 }
 const rows=url.includes('p5_products')?
   count(12,{category:Number(new URL(url).searchParams.get('category').slice(3))}):
   count(10,{customer})
 return {ok:true,headers:{get:()=> 'shop-ro-1'},json:async()=>rows}
}
process.once('beforeExit',()=>console.log(JSON.stringify(receipts)))
"""
        lines=subprocess.check_output([shutil.which("node"),"-e",stub+load.CLIENT,"127.0.0.1"],
                env={"AUTH_JWT_SECRET":"test-only"},text=True).splitlines()
        result,receipts=map(json.loads,lines)
        self.assertEqual(len(receipts),624)
        self.assertEqual(len(set(receipts)),624)
        self.assertEqual([(row["catalog"],row["history"],row["orders"]) for row in result["stages"]],
                         [(120,72,48),(480,288,192),(960,576,384)])
        audit=dict(digest=hashlib.sha256(",".join(sorted(receipts)).encode()).hexdigest(),
                   orders=624,history=100000,inventory=True)
        self.assertEqual(load.check(result,audit)["verified_orders"],624)
        for bad in (dict(digest="bad"),dict(history=1),dict(orders=623),dict(inventory=False)):
            with self.assertRaises(ValueError):
                load.check(result,dict(audit,**bad))
        broken=copy.deepcopy(result)
        broken["stages"][0]["failed"]=1
        with self.assertRaises(ValueError):
            load.check(broken,audit)

        opts=dict(reader="127.0.0.2",rounds={12:2,48:2,96:2})
        lines=subprocess.check_output([shutil.which("node"),"-e",stub+load.CLIENT,"127.0.0.1",json.dumps(opts)],
                env={"AUTH_JWT_SECRET":"test-only"},text=True).splitlines()
        result,receipts=map(json.loads,lines)
        audit.update(orders=1248,digest=hashlib.sha256(",".join(sorted(receipts)).encode()).hexdigest())
        verified=load.check(result,audit,comparison=True)
        self.assertEqual(verified["verified_orders"],1248)
        import v3_compare
        start=dict(cpu=0,disk=0,wait=0,wal=0)
        end=dict(cpu=1000000,disk=100,wait=1,wal=20,memory=1000,lag=0)
        report=v3_compare.report(verified,start,end,3600)
        self.assertEqual(report["replicaCatalogShare"],1)
        self.assertAlmostEqual(report["estimatedCostPer1000"],report["windowSeconds"]*1000/6240)
        self.assertIsNone(v3_compare.report(verified,start,end,None)["estimatedCostPer1000"])
        timed=dict(diagnose=True,reader="127.0.0.2",stages=[12],ledger=True,fixedWindow=True,seconds=.05)
        rows=subprocess.check_output([shutil.which("node"),"-e",stub+load.CLIENT,"127.0.0.1",json.dumps(timed)],
                env={"AUTH_JWT_SECRET":"test-only"},text=True,timeout=10).splitlines()
        sample,receipts=map(json.loads,rows)
        stage,=sample["stages"]
        self.assertEqual(stage["measuredSeconds"],.05)
        self.assertEqual(set(stage["requestLatency"]),{"catalog","history","buy"})
        self.assertEqual(sum(x["samples"] for x in stage["requestLatency"].values()),stage["measuredSuccess"])
        self.assertLessEqual(stage["measuredSuccess"],stage["success"])
        self.assertEqual(stage["requests"],len(sample["ledger"]))
        self.assertEqual({row[3] for row in sample["ledger"] if row[3]},
                         {receipt.split(":")[0] for receipt in receipts})
        self.assertTrue(all(row[4]=="ok" for row in sample["ledger"]))
        self.assertNotIn("Bearer",rows[0])
        result["stages"][0]["sources"]["primary"]=1
        with self.assertRaises(ValueError):
            load.check(result,audit,comparison=True)

        stream=dict(opts,stages=[12],diagnose=True,ledger=True,stream="p5b_12_")
        rows=subprocess.check_output([shutil.which("node"),"-e",stub+load.CLIENT,"127.0.0.1",json.dumps(stream)],
                env={"AUTH_JWT_SECRET":"test-only"},text=True,timeout=10).splitlines()
        receipts=json.loads(rows.pop())
        self.assertEqual(len(rows),3)
        result=load.streamed_result(rows,"p5b_12_",12)
        audit.update(orders=len(receipts),digest=hashlib.sha256(",".join(sorted(receipts)).encode()).hexdigest())
        self.assertEqual(load.check(result,audit,comparison=True,stage=12)["verified_orders"],96)
        self.assertEqual(result["stages"][0]["requestLatency"]["buy"]["samples"],96)
        self.assertEqual(result["stages"][0]["readerHits"],{"shop-ro-1":240})
        bad=copy.deepcopy(result)
        bad["stages"][0]["readerHits"]["shop-ro-1"]-=1
        with self.assertRaisesRegex(ValueError,"reader totals"):
            load.check(bad,audit,comparison=True,stage=12)
        for invalid in (rows[1:],rows[:-1],rows[::-1],rows+rows):
            with self.assertRaises(ValueError):
                load.streamed_result(invalid,"p5b_12_",12)
        batch=json.loads(rows[0])
        ids=[r for r in batch["requests"] if r[3]]
        ids[0][3]=ids[1][3]
        with self.assertRaises(sqlite3.IntegrityError):
            load.streamed_result([json.dumps(batch),*rows[1:]],"p5b_12_",12)

    def test_steady_report_requires_matched_verified_windows(self):
        import v3_compare as compare
        rows=[dict(concurrency=n,measuredSeconds=600,measuredSuccess=1200000,requests=1200500,
                   client="dedicated",inventory=True,verified_orders=240100,orders=240100,failed=0,timeouts=0,
                   writerPool=16,replicaCatalogShare=0,requestLatency={"buy":{"p95_ms":100,"p99_ms":175},
                   "catalog":{"p95_ms":60,"p99_ms":180}}) for n in compare.LEVELS]
        split=[dict(r,replicaCatalogShare=1,measuredSuccess=1080000,requestLatency={
               "buy":{"p95_ms":115,"p99_ms":165},"catalog":{"p95_ms":85,"p99_ms":145}}) for r in rows]
        sample=dict(primary=dict(stages=rows),split=dict(stages=split),drained=True,requestedSecondsPerStage=[600]*3)
        report=compare.capacity_summary(sample,"docker-shared-vm")
        self.assertEqual(report["verifiedOrders"],240100*6)
        last=report["comparisons"][-1]
        self.assertEqual((last["throughputDeltaPct"],last["buyP95DeltaMs"]),(-10,15))
        self.assertEqual((last["catalogP95DeltaMs"],last["catalogP99DeltaMs"]), (25,-35))
        self.assertEqual((last["buyP99DeltaMs"],last["replicaCatalogShare"]), (-10,1))
        self.assertAlmostEqual(last["costPer1000AtHourlyRateOne"]["primary"],1/7200)
        for change in (dict(client="storage"),dict(measuredSeconds=599),dict(failed=1),dict(concurrency=48),
                       dict(verified_orders=1),dict(replicaCatalogShare=0),dict(writerPool=8),
                       dict(replicaCatalogShare=1.1),dict(requestLatency={}),
                       *(dict(requestLatency=dict(split[0]["requestLatency"],catalog=dict(p95_ms=70,p99_ms=v)))
                         for v in (None,True,float("nan"),float("inf"),69))):
            with self.subTest(change=change),self.assertRaises(ValueError):
                compare.capacity_summary(dict(sample,split=dict(stages=split[:2]+[dict(split[2],**change)])),"test")

    def test_preflight_cli_refuses_ambiguous_or_local_load_options(self):
        from pathlib import Path
        import sys
        script=Path(__file__).with_name("v3_compare.py")
        for args in ([],["--output","unused"],["--steady-seconds","1","2","3"],
                     ["--bind-images"],["--move"],["--reader-steps"]):
            with self.subTest(args=args):
                target=["--target-lab","unused"] if args else []
                result=subprocess.run([sys.executable,"-IB",str(script),"--check-only",*target,*args],
                                      capture_output=True,text=True)
                self.assertEqual(result.returncode,2,result.stderr)
                self.assertIn("--check-only",result.stderr)
                self.assertNotIn("Traceback",result.stderr)

    def test_owned_target_checks_all_node_identities_and_readiness(self):
        import v3_capacity_target as adapter
        expected=[dict(name=n,uid=n+"-uid") for n in ("db","meter")]
        nodes=[dict(metadata=m,status={"conditions":[dict(type="Ready",status="True")]}) for m in expected]
        adapter.ready_nodes(nodes,expected)
        for bad in (nodes[:1],nodes+nodes[:1],[nodes[0]]*2,
                    [nodes[0],dict(nodes[1],metadata=dict(expected[1],uid="foreign"))],
                    [nodes[0],dict(nodes[1],metadata=dict(expected[1],deletionTimestamp="now"))],
                    [nodes[0],dict(nodes[1],status={})],
                    [nodes[0],dict(nodes[1],status={"conditions":[dict(type="Ready",status="False")]})]):
            with self.assertRaises(ValueError):
                adapter.ready_nodes(bad,expected)

    def test_owned_preflight_never_publishes_or_mutates(self):
        import v3_capacity_target as adapter
        target=adapter.Target.__new__(adapter.Target)
        target.record={"name":"shop"}
        target.observe=Mock(return_value=dict(members=[],healthy=[]))
        target.call=Mock()
        with patch.object(adapter.v3_evolve,"_get",return_value={"metadata":dict(uid="u",generation=7)}), \
                patch.object(adapter.v3_route,"sample") as sample:
            target.check_idle()
            sample.assert_called_once_with(target.call,target.record,{},publish=False,expected_route=("u",7))
            for field in ("members","healthy"):
                target.observe.return_value=dict(dict(members=[],healthy=[]),**{field:["reader"]})
                with self.assertRaisesRegex(ValueError,"drained"):
                    target.check_idle()
            self.assertEqual(sample.call_count,1)
            target.call.assert_not_called()

    def test_owned_preflight_requires_usable_metrics(self):
        import v3_compare as compare
        import v3_capacity_target as adapter
        config=Mock()
        config.read_text.return_value='{}'
        with patch.object(adapter,"Target") as ctor,patch.object(compare,"database_counters") as counters, \
                patch.object(compare,"peaks") as peaks:
            target=ctor.return_value
            for lag in (None,-1,float("nan")):
                counters.return_value=dict(lag=lag,wal=1,wait=0)
                with self.assertRaisesRegex(ValueError,"counters"):
                    compare.owned_target(config)
            counters.return_value=dict(lag=0,wal=1,wait=0)
            peaks.side_effect=ValueError("missing Prometheus data")
            with self.assertRaisesRegex(ValueError,"Prometheus"):
                compare.owned_target(config)
            peaks.side_effect=None
            self.assertIs(compare.owned_target(config),target)
            self.assertEqual(ctor.call_args.args[1],["p5b_12_products","p5b_48_products","p5b_96_products"])
            target.guard.assert_called_once_with()
            target.check_idle.assert_called_once_with()
            target.create_load.assert_not_called()

    def test_owned_target_refuses_wrong_project_policy_and_node_before_writes(self):
        import v3_capacity_target as adapter
        tables=["p5b_12_products","p5b_48_products","p5b_96_products"]
        config=dict(kubeconfig="/tmp/config",state="/tmp/unused",cluster="cluster",operation="op",
                    meter="meter",meterUID="meter-uid",writerDisk="vda")
        def node(name):
            return dict(name=name,uid=name+"-uid")
        layout=dict(cluster="cluster",readPolicy=adapter.v3_reads.policy(dict(eventualTables=tables)),
                    db=node("db"),app=node("app"),replicas=[node("a"),node("b")],readers=[node("reader")])
        record=dict(namespace="lab",name="shop",operation="op",identity=layout)
        with patch.object(adapter.release,"kubectl") as cli,patch.object(adapter.v3_recovery,"snapshot",return_value=record):
            for change in (dict(cluster="wrong"),dict(operation="wrong"),dict(meter="db"),
                           dict(meterUID="reader-uid"),dict(writerDisk="../vda")):
                with self.subTest(change=change),self.assertRaises(ValueError):
                    adapter.Target(dict(config,**change),tables)
            with self.assertRaises(ValueError):
                adapter.Target(config,["catalog"])
            record["namespace"]="prod"
            with self.assertRaises(ValueError):
                adapter.Target(config,tables)
            cli.return_value.assert_not_called()

    def test_owned_target_counters_and_passive_watch(self):
        import v3_capacity_target as adapter
        from pathlib import Path
        target=adapter.Target.__new__(adapter.Target)
        target.state=Path("/lab")
        target.record=dict(operation="test")
        target.members=[dict(name="app"),dict(name="writer")]
        target.writer="shop-pg"
        target.disk="vda"
        def call(verb,path,*args,**kw):
            if verb=="get":
                name=path.split("/nodes/")[1].split("/")[0]
                return json.dumps(dict(node=dict(nodeName=name,cpu=dict(usageCoreNanoSeconds=12000),
                                                  memory=dict(workingSetBytes=500))))
            return b"254 0 vda 10 0 0 20 30 0 100 80 0 0 0\n254 1 vda1 1 0 0 20 30 0 200 80 0 0 0"
        target.call=call
        sample=target.resources()
        self.assertEqual((sample["cpu"],sample["operations"],sample["ioMillis"],sample["disk"]),(24,40,100,51200))
        with patch.object(adapter.checkpoint,"snapshot") as read,patch.object(adapter.time,"time",return_value=101):
            read.return_value=dict(operation="test",members=[],sample=dict(time=100))
            self.assertEqual(target.observe()["members"],[])
            read.return_value["sample"]["time"]=50
            with self.assertRaises(ValueError):
                target.observe()

    def test_load_cleanup_only_removes_the_created_uid(self):
        from types import SimpleNamespace
        from v3_capacity_target import Target
        target=Target.__new__(Target)
        target.load_uid=None
        target.args=SimpleNamespace(meter_node="meter")
        target.call=Mock(return_value=json.dumps(dict(metadata=dict(uid="created"),spec=dict(nodeName="meter"))))
        target.cleanup()
        target.call.assert_not_called()
        target.create_load(dict(spec={}),[60,120,360])
        self.assertEqual(json.loads(target.call.call_args.kwargs["body"])["spec"]["restartPolicy"],"Never")
        target.call.return_value=b""
        target.cleanup()
        _,delete,wait,check=target.call.call_args_list
        self.assertEqual(delete.args[:3],("delete","--raw","/api/v1/namespaces/lab/pods/shop-load"))
        self.assertEqual(json.loads(delete.kwargs["body"])["preconditions"],dict(uid="created"))
        self.assertEqual(wait.args,("wait","--for=delete","pod/shop-load","--timeout=90s"))
        self.assertGreater(wait.kwargs["timeout"],90)
        self.assertEqual(check.args,("get","pod/shop-load","--ignore-not-found","-o","name"))
        target.cleanup()
        self.assertEqual(target.call.call_count,4)

    def test_load_cleanup_blocks_success_without_deleting_a_replacement(self):
        from pathlib import Path
        from tempfile import TemporaryDirectory
        import v3_compare as compare
        from v3_capacity_target import Target
        for workload_failed in (False,True):
            for replies in ([b"",ValueError("wait timeout")],[b"",b"",b"pod/shop-load"]):
                target=Target.__new__(Target)
                target.load_uid="created"
                target.call=Mock(side_effect=replies)
                with self.subTest(workload_failed=workload_failed,replies=replies),TemporaryDirectory() as tmp:
                    output=Path(tmp)/"result.json"
                    expected=RuntimeError if workload_failed else ValueError
                    with self.assertRaises(expected),compare.record_failures(output,None) as progress:
                        with compare.finish_load(target,progress):
                            progress["completed"].append({"orders":42})
                            if workload_failed:
                                raise RuntimeError("private diagnostic")
                    report=json.loads(output.read_text())
                    self.assertEqual(report["status"],"failed")
                    self.assertEqual(report["error"],expected.__name__)
                    self.assertEqual(report["cleanup"],dict(status="failed",error="ValueError"))
                    self.assertEqual(report["completed"],[{"orders":42}])
                    self.assertNotIn("private diagnostic",output.read_text())
                    self.assertEqual(target.load_uid,"created")
                    self.assertEqual(sum(c.args[0]=="delete" for c in target.call.call_args_list),1)

    def test_per_stage_report(self):
        import v3_compare as compare
        self.assertEqual(compare.disk_sample(
            "254 0 vda 10 0 0 20 30 0 0 80 0 0 0\n254 1 vda1 10 0 0 20 30 0 0 80 0 0 0"),(40,100))
        self.assertEqual(compare.disk_sample(""),(0,0))
        sample=dict(stages=[dict(success=100,seconds=5,catalog=50,sources=dict(replica=20))])
        start=dict(cpu=0,disk=0,wait=0,wal=0,operations=20,ioMillis=100)
        end=dict(start,operations=30,ioMillis=125,memory=1000,lag=0)
        report=compare.report(sample,start,end,None)
        self.assertEqual(report["vmDiskAwaitMs"],2.5)
        self.assertEqual(report["replicaCatalogShare"],.4)
        with self.assertRaises(ValueError):
            compare.report(sample,start,dict(end,operations=0),None)
        before=dict(start,nodes={"app":[100,3]})
        after=dict(end,nodes={"app":[2000100,10]})
        self.assertEqual(compare.report(sample,before,after,None)["nodes"]["app"],
                         dict(cpuSeconds=2,throttledPeriods=7))
        with self.assertRaises(ValueError):
            compare.report(sample,before,dict(end,nodes={"app":[2000100,2]}),None)
        a=dict(start,components={"db-1":("db/postgres",500),"old":("app/rest",2)})
        b=dict(end,components={"db-1":("db/postgres",500500),"new":("app/rest",5000)})
        self.assertEqual(compare.report(sample,a,b,None)["componentCpuSeconds"],{"db/postgres":0.5})
        with self.assertRaises(ValueError):
            compare.report(sample,a,dict(end,components={"db-1":("db/postgres",400)}),None)
        prefixes=compare.tables(True,True)+compare.tables(False,True)
        self.assertEqual(len(set(prefixes)),8)
        for prefix in prefixes:
            self.assertIn("2026-01-01",compare.fixture(prefix))
            self.assertIn(prefix+"products",compare.fixture(prefix))

    def test_replication_control_pins_each_wal_sender(self):
        import v3_compare as compare
        streams=[["shop-ro-1",42,"start"],["shop-ro-2",45,"start"]]
        names=["shop-ro-2","shop-ro-1"]
        def read(rows):
            return compare.reader_streams(Mock(return_value=json.dumps(rows)),names)
        self.assertEqual(read(streams),streams)
        self.assertNotEqual(read([streams[0],["shop-ro-2",46,"later"]]),streams)
        for changed in ([],streams[:1],[streams[0],streams[0]]):
            with self.assertRaises(ValueError):
                read(changed)

    def test_unexpected_replay_targets_rejected_before_sql(self):
        import v3_compare
        call=Mock()
        with self.assertRaises(ValueError):
            v3_compare.verify_replay(call,Mock(),Mock(),"127.0.0.1",Mock(),["shop-pg"])
        call.assert_not_called()

    def test_prometheus_window_and_missing_sample(self):
        import v3_compare
        rows=[dict(metric={"__name__":name},values=[[123,"10"],[125,"8"]]) for name in
              ("sbi_pg_replay_lag_bytes","sbi_pool_backends","sbi_pool_clients","sbi_pool_waiting")]
        call=Mock(return_value=json.dumps(dict(status="success",data=dict(result=rows))))
        self.assertEqual(v3_compare.peaks(call,12.5)["sbi_pool_clients"],10)
        self.assertIn("13s",call.call_args.args[-1])
        self.assertNotIn("max_over_time",call.call_args.args[-1])
        call.return_value=json.dumps(dict(status="success",data=dict(result=rows[1:])))
        with self.assertRaises(ValueError):
            v3_compare.peaks(call,5)

    def test_mixed_traffic_refuses_other_projects(self):
        import v3_pool_traffic
        call=Mock()
        with self.assertRaises(ValueError):
            v3_pool_traffic.verify(call,dict(name="shop",namespace="lab",identity=dict(db=dict(name="prod"))),Mock())
        call.assert_not_called()


class FailedStage(unittest.TestCase):
    def test_timeout_preserves_histogram_and_blocks_acceptance(self):
        import v3_compare as compare
        table="p5b_12_"
        observation=dict(resources=dict(cpuSeconds=5,walBytes=150),path="split")
        requests=[[0,w,i,None,"timeout"] for w in range(12) for i in range(20)]
        summary=dict(measuredSuccess=0,measuredSeconds=5,failed=240,timeouts=240,p95_ms=3500,p99_ms=3510)
        lines=[json.dumps(dict(table=table,requests=requests,round=0)),
               json.dumps(dict(table=table,stages=[summary]))]
        with self.assertRaisesRegex(ValueError,"failed or misrouted"):
            load.streamed_result(lines,table,12,observation=observation)
        progress=dict(current=observation,completed=[dict(concurrency=12,path="primary")])
        report=compare.failed_report(progress,10,RuntimeError("private command"))
        self.assertEqual(report["status"],"failed")
        self.assertEqual(report["current"]["verification"],"failed")
        self.assertEqual(report["current"]["load"],summary)
        self.assertIsNone(report["current"]["estimatedCostPer1000"])
        self.assertEqual(report["current"]["resources"]["walBytes"],150)
        self.assertEqual(len(report["completed"]),1)
        self.assertNotIn("private",json.dumps(report))
        self.assertNotIn("capacity",report)

    def test_failure_written_once_and_still_raises(self):
        import tempfile
        from pathlib import Path
        import v3_compare as compare
        with tempfile.TemporaryDirectory() as directory:
            path=Path(directory)/"failed.json"
            with self.assertRaisesRegex(ValueError,"inventory"):
                with compare.record_failures(path,36) as progress:
                    progress["current"]=dict(load=dict(measuredSeconds=10,measuredSuccess=100))
                    raise ValueError("inventory mismatch")
            self.assertEqual(json.loads(path.read_text())["current"]["estimatedCostPer1000"],1)
            with self.assertRaises(FileExistsError):
                with compare.record_failures(path,None):
                    raise RuntimeError()
            self.assertEqual(json.loads(path.read_text())["error"],"ValueError")

    def test_cut_stream_recovers_only_complete_records_for_failed_stage(self):
        import tempfile
        from pathlib import Path
        import v3_compare as compare
        with tempfile.TemporaryDirectory() as directory:
            path=Path(directory)/"cut.json"
            ledger=path.with_suffix(".orders.jsonl")
            batch=dict(table="second",round=0,requests=[[0,0,0,None,"timeout"],[0,0,1,None,"ok"]])
            ledger.write_text(json.dumps(dict(batch,table="first"))+"\n"+json.dumps(batch)+'\n{"table":')
            with self.assertRaises(TimeoutError):
                with compare.record_failures(path,None) as progress:
                    progress["current"]=dict(table="second",phase="load")
                    raise TimeoutError()
            stage=json.loads(path.read_text())["current"]
            self.assertEqual(stage["partialLedger"],dict(requests=2,failed=1,timeouts=1))
            self.assertNotIn("load",stage)

    @unittest.skipUnless(shutil.which("node"),"node unavailable")
    def test_real_generator_timeout_report_includes_observations(self):
        from pathlib import Path
        from types import SimpleNamespace
        import tempfile
        import v3_compare as compare

        def stream(args,ledger,primary,prefix,opts):
            body="global.fetch=async()=>{throw Object.assign(Error(),{name:'TimeoutError'})};"
            program=body+load.CLIENT.replace("p5_",prefix)
            subprocess.run([shutil.which("node"),"-e",program,primary,
                json.dumps(dict(opts,stream=prefix,rounds={12:1}))],check=True,timeout=10,
                stdout=ledger,env={"AUTH_JWT_SECRET":"synthetic"})
            return 0

        def call(*args,**kwargs):
            if args[0]=="exec":
                self.assertIn("p5_burst_12_products",args[7])
                return b"true"
            if args[0]=="get":
                if args[1].startswith("service/"):
                    return json.dumps(dict(spec=dict(clusterIP="10.0.0.1")))
                env=[dict(name="PGRST_DB_POOL",value="8"),dict(name="PGRST_DB_PREPARED_STATEMENTS",value="false")]
                pod=dict(containers=[dict(name="rest",env=env)])
                return json.dumps(dict(spec=dict(replicas=1,template=dict(spec=pod))))
        args=SimpleNamespace(database_node="sbi-v3-db",meter_node="sbi-v3-meter")
        journal=Mock()
        journal.read.return_value=dict(name="shop",namespace="lab",database=dict(failover=dict(primary="shop-pg")))
        audit=dict(orders=0,history=100000,inventory=True,digest=None)
        a=dict(wal=2,cpu=5,disk=0,wait=0,memory=10,lag=1)
        with tempfile.TemporaryDirectory() as directory:
            path=Path(directory)/"failed.json"
            with (patch.object(load,"run",return_value=None),patch.object(compare,"stream_client",stream),
                  patch.object(compare.core_pg,"sql",side_effect=lambda *a:"[]" if "json_agg(id)" in a[-1] else json.dumps(audit)),
                  patch.object(compare,"counters",side_effect=[a,dict(a,wal=9,cpu=1000005)]),
                  patch.object(compare,"peaks",return_value={"sbi_pool_waiting":2}),
                  patch.object(compare.time,"sleep"),self.assertRaisesRegex(ValueError,"failed or misrouted"),
                  compare.record_failures(path,None) as progress,path.with_suffix(".orders.jsonl").open("x+") as ledger):
                compare.compare(call,args,journal,0,None,ledger,progress=progress,steady=[1,1,1])
            report=json.loads(path.read_text())
            stage=report["current"]
            self.assertEqual(report["completed"],[])
            self.assertEqual(stage["path"],"burst")
            self.assertEqual(stage["load"]["errors"],{"timeout":240})
            self.assertEqual(stage["settlement"]["unconfirmedAbsentAtCheck"],48)
            self.assertEqual(stage["settlement"]["unconfirmedCommitted"],0)
            self.assertEqual(stage["load"]["rps"],0)
            self.assertIn("p99_ms",stage["load"])
            self.assertEqual(stage["resources"]["walBytes"],7)
            self.assertEqual(stage["resources"]["cpuSeconds"],1)
            self.assertEqual(stage["prometheusMax"]["sbi_pool_waiting"],2)
            self.assertEqual(stage["database"]["orders"],0)
            self.assertNotIn("synthetic",path.read_text())

            # A process failure on the next stage retains the preceding verified
            # stage and takes the final host sample without reissuing a write.
            done=dict(concurrency=12,rounds=1,success=240,failed=0,catalog=120,history=72,
                      orders=48,sources=dict(primary=120,replica=0),requests=240,
                      seconds=1,measuredSeconds=1,measuredSuccess=240)
            audit.update(orders=48,digest="verified")
            path=Path(directory)/"interrupted.json"
            with (patch.object(load,"run",return_value=None),
                  patch.object(compare,"stream_client",side_effect=[0,TimeoutError()]) as client,
                  patch.object(load,"streamed_result",return_value=dict(stages=[done],digest="verified")),
                  patch.object(compare.core_pg,"sql",return_value=json.dumps(audit)),
                  patch.object(compare,"counters",side_effect=[a,dict(a,wal=9),a,dict(a,wal=10)]),
                  patch.object(compare,"peaks",return_value={"sbi_pool_waiting":1}),
                  patch.object(compare.time,"sleep"),patch("builtins.print"),self.assertRaises(TimeoutError),
                  compare.record_failures(path,None) as progress,path.with_suffix(".orders.jsonl").open("x+") as ledger):
                compare.compare(call,args,journal,0,None,ledger,progress=progress,steady=[1,1,1])
            report=json.loads(path.read_text())
            self.assertEqual(client.call_count,2)
            self.assertEqual(report["completed"][0]["verified_orders"],48)
            self.assertEqual(report["current"]["concurrency"],48)
            self.assertEqual(report["current"]["resources"]["walBytes"],8)
            self.assertEqual(report["current"]["phase"],"load")
