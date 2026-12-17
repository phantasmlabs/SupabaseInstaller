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

    @patch.object(route.core_pg,"sql")
    def test_lag_isolate_rejoin_drain_and_failover(self,sql):
        pod=dict(metadata={},status=dict(podIP="10.0.1.2",conditions=[dict(type="Ready",status="True")]))
        def call(verb,*args,**kwargs):
            if verb=="get":
                return json.dumps(dict(items=[pod]))
            return kwargs["body"]
        def run(readers):
            sql.side_effect=[json.dumps(self.writer),json.dumps(self.row)]
            return route.sample(call,self.record,readers,1)
        self.row["paused"]="paused"
        self.assertEqual(run([self.reader])["routes"],[])
        self.row["paused"]="not paused"
        self.assertEqual(run([self.reader])["routes"],[dict(name=self.reader,ip="10.0.1.2")])
        pod["status"]["conditions"]=[]
        self.assertEqual(run([self.reader])["routes"],[])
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
  send('HEAD','/orders')
  tick=2000
  send('GET','/orders')
  assert.deepEqual(calls,['10.0.0.2','10.0.1.2','10.0.0.2'])
})()
"""
        import os
        subprocess.run(["node","-e",script],env={**os.environ,"PRIMARY":"10.0.0.2"},check=True,timeout=10)


if __name__=="__main__":
    unittest.main()
