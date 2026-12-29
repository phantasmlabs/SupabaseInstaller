import base64
import json
from unittest import TestCase, mock

import v3_sync as sync


class Sync(TestCase):
    def setUp(self):
        nodes = [dict(name=k, uid=k+"-uid", ip=f"10.0.0.{i}") for i,k in enumerate("abc",1)]
        self.layout = dict(cluster="cluster", db=nodes[0], replicas=nodes[1:])
        self.record = dict(operation="a"*32, cluster="cluster", name="shop", namespace="lab",
                           identity=self.layout, keysUID="keys")
        self.data = {"ca.crt":b"testCA","server.crt":b"leaf","sodium":b"key","roles.sql":b""}
        sync.bootstrap(self.data)
        self.journal = mock.Mock()

    def get(self, verb, ref, *args):
        meta = dict(uid=ref,annotations={sync.pg.OWNER:self.record["operation"]})
        spec = dict(selector={"sbi-v3-database":self.record["operation"]},
                    template=dict(spec=dict(nodeName="a")))
        if ref.startswith("node/"):
            meta["uid"] = ref[-1]+"-uid"
            spec["podCIDR"] = f"10.42.{ord(ref[-1])-96}.0/24"
        elif ref.startswith("service/"):
            spec["clusterIP"] = "10.43.0.1"
        return json.dumps(dict(metadata=meta,spec=spec))

    def test_restricted_credentials_and_hba(self):
        data = self.data
        password = data["stream.pass"].strip().split(b":")[-1]
        self.assertEqual(len(password),64)
        self.assertNotIn(password,data["roles.sql"])
        self.assertIn(b"REPLICATION NOSUPERUSER PASSWORD 'SCRAM-SHA-256",data["roles.sql"])
        self.assertEqual(sync.hba(self.get,self.layout),[
            f"hostssl replication sbi_stream 10.42.{i}.0/24 scram-sha-256" for i in (2,3)])
        self.layout["replicas"][0]["uid"]="changed"
        with self.assertRaisesRegex(ValueError,"replaced"):
            sync.hba(self.get,self.layout)
        self.layout["replicas"][0]=self.layout["db"]
        with self.assertRaisesRegex(ValueError,"distinct"):
            sync.hba(self.get,self.layout)

    def install(self):
        sync.setup(self.get,self.record,self.journal,self.data)

    @mock.patch.object(sync.ha,"sql",return_value="")
    def test_unsafe_writer(self, sql):
        with self.assertRaisesRegex(ValueError,"unsafe"):
            self.install()
        self.journal.write.assert_not_called()

    @mock.patch.object(sync.ha,"wait",side_effect=lambda f: f() or (_ for _ in ()).throw(ValueError("lag")))
    @mock.patch.object(sync.ha,"verify_receivers",return_value=True)
    @mock.patch.object(sync.ha,"sql")
    @mock.patch.object(sync.ha,"standby")
    @mock.patch.object(sync.elastic_host,"create")
    def test_replay_barrier_then_idempotent_install(self, create, standby, sql, verify, wait):
        sql.side_effect=["123",sync.ha.SYNC,"0/AC","t","f"]
        with self.assertRaisesRegex(ValueError,"lag"):
            self.install()
        self.assertNotIn("synchronous",self.record["database"]["replication"])
        verify.assert_not_called()
        for _ in range(2):
            sql.side_effect=["123",sync.ha.SYNC,"0/AC","t","t"]
            self.install()
        self.assertTrue(verify.call_args.args[4])
        self.assertEqual(standby.call_count,6)
        self.assertIn("sslmode=verify-full",standby.call_args.args[5])
        self.assertEqual(base64.b64decode(create.call_args.kwargs["data"]["ca"]),b"testCA")
        db = self.record["database"]
        self.assertEqual(db["failover"]["primary"],"shop-pg")
        self.assertTrue(db["replication"]["synchronous"])
        self.assertNotIn(self.data["stream.pass"].strip().decode(),json.dumps(self.record))
        db["failover"]["generation"]=1
        sql.side_effect=["123",sync.ha.SYNC]
        with self.assertRaisesRegex(ValueError,"binding changed"):
            self.install()
        self.assertEqual(standby.call_count,6)
