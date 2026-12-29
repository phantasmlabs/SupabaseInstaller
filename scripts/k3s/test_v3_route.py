import hashlib
import json
import shutil
import subprocess
import unittest
from unittest.mock import Mock, patch

import v3_route as route


class ReadRoute(unittest.TestCase):
    def setUp(self):
        self.record=dict(name="shop",namespace="lab",operation="owner",identity={"app":{"name":"app"}},
            database={"failover":{"primary":"shop-pg","phase":"watch"},
                      "replication":{"identity":{"system":"42"}}})
        self.reader="shop-ro-1"
        self.writer=dict(system="42",flush="0/200",timeline="0000000A",streams=[[self.reader,"10.0.1.2"]])
        self.row=dict(system="42",recovery=True,fsync="on",paused="not paused",replay="0/1FF",
                      receiver=dict(state="streaming",timeline=10))

    def test_checkpoint_identity_pause_stream_and_lag(self):
        eligible=lambda row:route.eligible(row,self.writer,self.reader,"10.0.1.2",1)
        self.assertTrue(eligible(self.row))
        for change in [dict(system="43"),dict(replay="0/1FE"),dict(receiver=None),
                       dict(receiver=dict(state="streaming",timeline=9)),dict(recovery=False),
                       dict(paused="pause requested"),dict(fsync="off")]:
            with self.subTest(change=change):
                self.assertFalse(eligible(dict(self.row,**change)))
        self.writer["streams"]=[[self.reader,"10.0.1.3"]]
        self.assertFalse(eligible(self.row))

    def test_reader_socket_budget_keeps_old_commands_byte_identical(self):
        for count,tables,expected in ((0,[],False),(1,[],False),(1,["catalog"],True),
                                      (2,[],False),(2,["catalog"],True),(5,["catalog"],True)):
            layout=dict(app=dict(name="app"),readers=[{}]*count,readPolicy=dict(eventualTables=tables))
            record=dict(self.record,identity=layout)
            self.assertEqual(route.proxy_source(record),route.PROXY)
            route.pin_proxy(record)
            spec=route.manifest(record,"10.0.0.1")
            command=spec["template"]["spec"]["containers"][0]["command"]
            self.assertEqual(command,["node","-e",route.proxy_source(record)])
            self.assertEqual("maxSockets:" in command[2],expected)
            if not expected:
                self.assertEqual(command[2],route.PROXY)
        for invalid in (True,0,1024,"5"):
            with self.assertRaises(ValueError):
                route.proxy_source(dict(record,readerSockets=invalid))

    def test_single_reader_limit_applies_only_to_new_one_slot_projects(self):
        identity=dict(readers=[{}],readPolicy=dict(eventualTables=["catalog"]))
        old=dict(identity=identity)
        new=dict(old)
        route.pin_proxy(new)
        self.assertEqual(route.proxy_source(old),route.PROXY)
        self.assertIsNone(route.socket_limit(old,1))
        self.assertEqual(route.socket_limit(new,1),8)
        self.assertIn("maxSockets:8,maxFreeSockets:8,",route.proxy_source(new))
        for count in (0,2,True):
            with self.assertRaises(ValueError):
                route.socket_limit(new,count)
        for changed in (dict(readerSocketBudget=10),dict(identity=dict(readers=[{},{}])),
                        dict(readerSockets=8.0),dict(readerSockets="8")):
            with self.assertRaises(ValueError):
                route.proxy_source(dict(new,**changed))

    def test_reader_budget_compatibility(self):
        record=dict(self.record,identity=dict(readers=[{}]*5,readPolicy=dict(eventualTables=["catalog"])))
        legacy=dict(record,readerSockets=5)
        self.assertEqual(route.proxy_source(legacy),route.PROXY.replace(
            "maxFreeSockets:64,","maxSockets:5,maxFreeSockets:5,"))
        self.assertEqual(route.socket_limit(legacy,5),5)
        route.pin_proxy(record)
        self.assertEqual([route.socket_limit(record,n) for n in range(1,6)],[5,5,3,2,2])
        self.assertEqual([route.queued_socket_limit(record,n) for n in range(1,6)],[5,5,2,2,1])
        prior=dict(record)
        self.assertEqual(prior.pop("readerQueueBudget"),8)
        self.assertEqual([route.queued_socket_limit(prior,n) for n in range(1,6)],[5,5,3,2,2])
        self.assertEqual(hashlib.sha256(route.proxy_source(prior).encode()).hexdigest(),
                         "b3fe531d4ad28f32a47118c45360e6b47de997a3285070c2b4b4e4cfd9394ae2")
        for invalid in (dict(legacy,readerQueueBudget=8),dict(readerQueueBudget=8),
                        *(dict(record,readerQueueBudget=v) for v in (None,True,8.0,"8",7,10))):
            with self.assertRaises(ValueError):
                route.proxy_source(invalid)
        for value in (None,True,10.0,8,20):
            with self.assertRaises(ValueError):
                route.proxy_source(dict(record,readerSocketBudget=value))

    @unittest.skipUnless(shutil.which("node"), "local Node unavailable")
    def test_envelope_changes_only_with_admitted_members(self):
        record=dict(identity=dict(readers=[{}]*5,readPolicy=dict(eventualTables=["catalog"])))
        route.pin_proxy(record)
        proxy=self.loopback(route.proxy_source(record))
        script="process.env.EVENTUAL_TABLES='[\"catalog\"]';"+proxy+"""
const assert=require('node:assert/strict')
const backend=http.createServer((req,res)=>res.end('catalog'))
backend.listen(0,'127.0.0.1',async()=>{
  const url=s=>'http://127.0.0.1:'+s.address().port
  let original
  for(const [n,expected] of [[1,5],[2,5],[3,3],[4,2],[5,2],[3,3],[2,5],[1,5]]){
    const routes=Array.from({length:n},(_,i)=>({name:'r'+i,ip:'127.0.0.1',uid:'pod'+i}))
    const body=JSON.stringify({routes,retain:routes.map(r=>r.name),ttl:20000})
    const response=await fetch(url(admin),{method:'POST',body})
    assert.equal((await response.json()).healthy.length,n)
    original??=pool[0].agent
    assert.equal(pool[0].agent,original)
    for(const p of pool){
      const steady=n<3 ? expected : Math.floor(8/n)
      assert.equal(p.agent.maxSockets,steady)
      assert.equal(p.agent.maxFreeSockets,steady)
      assert.equal(steady+Number(p.burst),expected)
    }
    const hits=await Promise.all(Array.from({length:20},async()=>{
      const res=await fetch(url(data)+'/catalog')
      assert.equal(await res.text(),'catalog')
      return res.headers.get('x-sbi-read-source')
    }))
    assert.deepEqual(new Set(hits),new Set(routes.map(r=>r.name)))
  }
  for(const s of [backend,admin,data]){s.close();s.closeAllConnections()}
})
"""
        subprocess.run(["node","-e",script],check=True,timeout=15)

    def test_lag_boundary_across_wal_segment_and_high_word_rollovers(self):
        def lsn(value):
            return f"{value >> 32:X}/{value & 0xffffffff:X}"
        for flush in (1 << 24, 1 << 32, (1 << 48) + 1):
            writer = dict(self.writer, flush=lsn(flush))
            for budget in (0, 1, 1024, 1 << 20):
                for lag in range(0, 2 * budget + 2, max(1, budget // 16)):
                    row = dict(self.row, replay=lsn(flush - lag))
                    self.assertEqual(route.eligible(row, writer, self.reader, "10.0.1.2", budget),
                                     lag <= budget, (flush, budget, lag))

    def test_local_rest_has_separate_tls_and_no_listen(self):
        pod={"containers":[],"volumes":[]}
        route.attach(pod,self.record)
        self.assertEqual(pod["hostAliases"],[dict(ip="127.0.0.1",hostnames=["shop-pg.lab.svc.cluster.local"])])
        rest,=pod["containers"]
        values={entry["name"]:entry.get("value") for entry in rest["env"]}
        self.assertEqual(values["PGRST_DB_CHANNEL_ENABLED"],"false")
        self.assertEqual(values["PGRST_DB_PREPARED_STATEMENTS"],"false")
        self.assertNotIn("shop-pg-keys",json.dumps(pod))

    @patch.object(route.elastic_host,"create")
    def test_no_public_admin_port_or_extra_credentials(self,create):
        call=Mock(return_value=json.dumps(dict(metadata={"annotations":{route.elastic_host.OWNER:"owner"}},
                                              spec={"clusterIP":"10.43.0.2"})))
        route.install(call,self.record)
        dep,svc=create.call_args_list
        self.assertEqual(svc.kwargs["spec"]["ports"],[dict(port=3000,targetPort=3000)])
        self.assertEqual(svc.args[2],"shop-read")
        spec=dep.kwargs["spec"]["template"]["spec"]
        self.assertFalse(spec["automountServiceAccountToken"])
        self.assertEqual(spec["containers"][0]["env"],[dict(name="PRIMARY",value="10.43.0.2")])

    def test_reader_probe_executes_on_the_bound_pod(self):
        call=Mock(return_value=b"ok")
        name=self.reader+"-abcdef-12345"
        route.core_pg.sql(call,self.reader,"supabase_admin","SELECT 1",pod=name)
        self.assertEqual(call.call_args.args[2],"pod/"+name)
        route.core_pg.sql(call,self.reader,"supabase_admin","SELECT 1")
        self.assertEqual(call.call_args.args[2],"deployment/"+self.reader)
        for invalid in ("", "shop-ro-2-abcdef-12345","../shop-pg",name+"/x"):
            with self.assertRaises(ValueError):
                route.core_pg.sql(call,self.reader,"supabase_admin","SELECT 1",pod=invalid)
        self.assertEqual(call.call_count,2)

    @patch.object(route.core_pg,"sql")
    def test_lag_isolate_rejoin_drain_and_failover(self,sql):
        pod=dict(metadata={"name":self.reader+"-abcdef-12345","uid":"read-1","labels":{"sbi-read":self.reader}},status=dict(podIP="10.0.1.2",conditions=[dict(type="Ready",status="True")]))
        self.record["identity"]["readPolicy"]=dict(eventualTables=["catalog_items"])
        def call(verb,*args,**kwargs):
            if args[0]=="deployment/shop-read":
                container=dict(command=["node","-e",route.PROXY],env=[dict(name="EVENTUAL_TABLES",value='["catalog_items"]')])
                return json.dumps(dict(metadata=dict(name="shop-read",namespace="lab",generation=1,uid="router",
                    annotations={route.elastic_host.OWNER:"owner"}),status=dict(observedGeneration=1,replicas=1,
                    readyReplicas=1,updatedReplicas=1),spec=dict(replicas=1,template=dict(spec=dict(containers=[container])))))
            if verb=="get":
                return json.dumps(dict(items=[pod]))
            self.assertEqual(args,("-i","deployment/shop-read","-c","route","--","/bin/busybox","wget",
                                   "-Y","off","-T","19","-qO-","--post-file=-","http://127.0.0.1:9091/"))
            self.assertEqual(kwargs["timeout"],25)
            return kwargs["body"]
        def run(readers):
            sql.side_effect=[json.dumps(self.writer),json.dumps(self.row)]
            return route.sample(call,self.record,readers,1)
        self.row["paused"]="paused"
        self.assertEqual(run([self.reader])["routes"],[])
        self.row["paused"]="not paused"
        self.assertEqual(run([self.reader])["routes"],[dict(name=self.reader,ip="10.0.1.2",uid="read-1")])
        self.assertEqual(sql.call_args.kwargs,dict(pod=self.reader+"-abcdef-12345"))
        pod["status"]["conditions"]=[]
        self.assertEqual(run([self.reader])["routes"],[])
        with self.assertRaisesRegex(ValueError,"revision changed"):
            route.sample(call,self.record,{},expected_route=("other",1))
        sql.side_effect=[json.dumps(self.writer)]
        with self.assertRaisesRegex(ValueError,"membership changed"):
            route.sample(call,self.record,{self.reader:"read-1"},expected_route=("router",1))
        self.assertEqual(route.sample(call,self.record,{},expected_route=("router",1))["routes"],[])
        self.assertEqual(run([])["retain"],[])
        self.record["database"]["failover"]["phase"]="elect"
        sql.reset_mock()
        self.assertEqual(run([self.reader])["routes"],[])
        sql.assert_not_called()

    @unittest.skipUnless(shutil.which("node"),"local Node unavailable")
    def test_proxy_filters_at_request_boundary_and_stale_routes_expire(self):
        # Replace socket I/O, preserving real routing, filtering and expiry logic.
        script="""
const httpMock=require('node:http'),assert=require('node:assert/strict')
let tick=0
global.performance={now:()=>tick}
const endpoints={}
httpMock.createServer=fn=>({listen:(port,host)=>{endpoints[port]=fn;if(port===9091)assert.equal(host,'127.0.0.1')}})
const calls=[]
httpMock.request=opts=>{
  calls.push(opts.host)
  return {on(){},end(){},destroy(){}}
}
"""+route.PROXY+"""
;(async()=>{
  const send=(method,url)=>{
    let code
    endpoints[3000]({method,url,headers:{},resume(){}},{on(){},writeHead(n){code=n;return {end(){}}}})
    return code
  }
  assert.equal(send('POST','/orders'),405)
  assert.equal(send('GET','/rpc/delete'),405)
  assert.equal(send('GET','/rpc%2fdelete'),405)
  send('GET','/orders?select=id')
  const cfg={routes:[{name:'shop-ro-1',ip:'10.0.1.2'}],retain:[],ttl:1000}
  await endpoints[9091]([JSON.stringify(cfg)],{end(){}})
  send('GET','/orders')
  send('HEAD','/catalog_items')
  tick=2000
  send('GET','/orders')
  assert.deepEqual(calls,['10.0.0.2','10.0.0.2','10.0.1.2','10.0.0.2'])
})()
"""
        import os
        subprocess.run(["node","-e",script],env={**os.environ,"EVENTUAL_TABLES":'["catalog_items"]',"PRIMARY":"10.0.0.2"},check=True,timeout=10)


    def loopback(self,source):
        return (source.replace("http.createServer((req,res)", "const data=http.createServer((req,res)")
                 .replace("http.createServer(async", "const admin=http.createServer(async")
                 .replace("port:3000", "port:backend.address().port")
                 .replace("3000,'0.0.0.0'", "0,'127.0.0.1'").replace("9091,'127", "0,'127"))

    @unittest.skipUnless(shutil.which("node"), "local Node unavailable")
    def test_queued_reads_stop_at_isolation_and_finish_on_normal_drain(self):
        for slots in (1,2,3,5):
            with self.subTest(slots=slots):
                record=dict(identity=dict(readers=[{}]*slots,readPolicy=dict(eventualTables=["catalog_items"])))
                route.pin_proxy(record)
                self.check_queued_reads(record,slots if slots>=3 else 1)

    def check_queued_reads(self,record,count):
        proxy=self.loopback(route.proxy_source(record))
        script="process.env.EVENTUAL_TABLES='[\"catalog_items\"]';"+proxy+"""
const assert=require('node:assert/strict')
const limit=Number(process.argv[1]),n=Number(process.argv[2]),total=limit+Math.max(3,n)
let releases=[],seen=0
const backend=http.createServer((req,res)=>{
  seen++
  releases.push(()=>res.end('catalog'))
})
const wait=async pred=>{
  const end=Date.now()+3000
  while(!pred()){
    assert.ok(Date.now()<end,'missing state transition')
    await new Promise(done=>setTimeout(done,5))
  }
}
backend.listen(0,'127.0.0.1',async()=>{
  const url=s=>'http://127.0.0.1:'+s.address().port
  const update=async(online,failover=false)=>{
    const routes=online?Array.from({length:n},(_,i)=>({name:'r'+i,ip:'127.0.0.1',uid:'a'+i})):[]
    const body=JSON.stringify({routes,retain:[],ttl:20000,failover})
    const r=await fetch(url(admin),{method:'POST',body})
    assert.equal(r.status,200)
    return r.json()
  }
  for(const isolate of [true,false]){
    seen=0
    releases=[]
    await update(true)
    const batch=Promise.all(Array.from({length:total},async()=>{
      const r=await fetch(url(data)+'/catalog_items')
      await r.text()
      return r.status
    }))
    await wait(()=>pending.size===total && seen===limit)
    if(n>=3){
      for(const p of pool){
        assert.equal(p.lent,true)
        assert.equal(p.extra.maxSockets,1)
        assert.equal(Object.values(p.extra.requests).flat().length,0)
        assert.equal(Object.values(p.agent.requests).flat().length,1)
      }
    }
    const empty=update(false,isolate)
    await wait(()=>!pool.length)
    if(!isolate){
      releases.splice(0).forEach(release=>release())
      await wait(()=>seen===total)
      releases.forEach(release=>release())
    }
    assert.deepEqual(await batch,Array(total).fill(isolate?503:200))
    assert.equal((await empty).active,0)
    assert.equal(seen,isolate?limit:total)
  }
  for(const s of [backend,admin,data]){s.close();s.closeAllConnections()}
})
"""
        subprocess.run(["node","-e",script,str(count*route.socket_limit(record,count)),str(count)],check=True,timeout=12)

    @unittest.skipUnless(shutil.which("node"), "local Node unavailable")
    def test_reader_connection_lease(self):
        # Exercise actual sockets on ephemeral loopback ports only.
        proxy=self.loopback(route.PROXY)
        script = '''process.env.EVENTUAL_TABLES='["catalog_items"]';''' + proxy + """
const assert=require('node:assert/strict')
let connections=0
let release,notify
const held=new Promise(resolve=>notify=resolve)
const backend=http.createServer((req,res)=>{
  if(req.headers.authorization==='slow'){
    release=()=>res.end('slow')
    notify()
  }else res.end(req.headers.authorization)
})
backend.on('connection',()=>connections++)
backend.listen(0,'127.0.0.1',async()=>{
  const url=s=>'http://127.0.0.1:'+s.address().port
  const update=async(uid,ttl=20000,failover=false)=>{
    const routes=Array.isArray(uid)?uid:uid?[{name:'reader',ip:'127.0.0.1',uid}]:[]
    const r=await fetch(url(admin),{method:'POST',body:JSON.stringify({routes,retain:[],ttl,failover})})
    assert.equal(r.status,200)
    return (await r.json()).healthy
  }
  const read=async authorization=>{
    const r=await fetch(url(data)+'/catalog_items',{headers:{authorization}})
    assert.equal(r.headers.get('x-sbi-read-source'),'reader')
    assert.equal(await r.text(),authorization)
  }
  await update('a')
  for(let i=0;i<200;i++)await read('user'+i)
  assert.equal(connections,1)
  await update('a')
  await read('same')
  assert.equal(connections,1)
  await update('b')
  await read('replacement')
  assert.equal(connections,2)
  await update(null)
  await update('b')
  await read('rejoined')
  assert.equal(connections,3)
  await update('b',1)
  await new Promise(resolve=>setTimeout(resolve,10))
  await update('b')
  await read('renewed')
  assert.equal(connections,4)
  // A cold burst may open 48 sockets. Identical warm bursts must reuse them.
  const burst=()=>Promise.all(Array.from({length:48},(_,i)=>read('worker'+i)))
  await burst()
  await burst()
  const warm=connections
  for(let i=0;i<6;i++)await burst()
  assert.ok(connections-warm<=4, 'warm burst churned '+(connections-warm)+' connections')
  assert.deepEqual(await update('b',10000,true),[])
  const pair=['a','b'].map(name=>({name,uid:name,ip:'127.0.0.1'}))
  await update(pair)
  const send=async authorization=>{
    const r=await fetch(url(data)+'/catalog_items',{headers:{authorization}})
    assert.equal(await r.text(),authorization)
    return r.headers.get('x-sbi-read-source')
  }
  const slow=send('slow')
  await held
  const fast=await send('one')
  await update(pair) // renewing the same UID must keep its outstanding count
  assert.equal(await send('two'),fast)
  assert.equal(await send('three'),fast)
  release()
  assert.notEqual(await slow,fast)
  assert.notEqual(await send('idle1'),await send('idle2'))
  for(const s of [backend,admin,data]){s.close();s.closeAllConnections()}
})
"""
        subprocess.run(["node","-e",script], check=True, timeout=15)


if __name__=="__main__":
    unittest.main()
