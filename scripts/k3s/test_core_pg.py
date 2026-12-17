import json
from unittest import TestCase, mock

import core_pg as ha


class Replication(TestCase):
    cores = [{"name":"node-b"}, {"name":"node-c"}]
    rows = "sbi_b|10.42.1.2|sbi_stream|t|streaming|quorum\nsbi_c|10.42.2.2|sbi_stream|t|streaming|quorum"

    def pods(self, *args):
        suffix = args[3][-1]
        pod = dict(metadata={}, spec=dict(nodeName="node-"+suffix),
                   status=dict(podIP="10.42.1.2" if suffix == "b" else "10.42.2.2",
                               conditions=[dict(type="Ready",status="True")]))
        return json.dumps({"items":[pod]})

    def verify(self, rows, sync=True):
        return ha.verify_receivers(self.pods, lambda _: rows, "shop-pg", self.cores, sync)

    def test_warm_peer_needs_ready_postgres_and_matching_wal_stream(self):
        def check(ready,rows,writer="shop-pg-g1"):
            pod=json.loads(self.pods(None,None,None,"b"))["items"][0]
            pod["metadata"]["labels"]={"sbi-writer":writer}
            pod["status"]=dict(podIP="10.42.1.2",phase="Pending",
                initContainerStatuses=[dict(name="postgres",state=dict(running={}),ready=ready)])
            return ha.verify_receivers(lambda *args:json.dumps(dict(items=[pod])),lambda q:rows,
                                       "shop-pg",self.cores[:1],True,warm="shop-pg-g1")
        row=self.rows.splitlines()[0]
        self.assertTrue(check(True,row))
        self.assertFalse(check(False,row))
        self.assertFalse(check(True,row.replace("quorum","async")))
        self.assertFalse(check(True,row.replace("10.42.1.2","10.42.1.3")))
        with self.assertRaisesRegex(ValueError,"wrong prepared"):
            check(True,row,"shop-pg-g2")

    def test_exact_quorum(self):
        self.assertTrue(self.verify(self.rows))
        self.assertTrue(self.verify(self.rows.replace("quorum","async"), False))
        for old,new in (("sbi_c","sbi_b"), ("10.42.2.2","10.42.1.2"), ("|t|","|f|"),
                        ("quorum","async"), ("streaming","catchup"), ("sbi_stream","other")):
            with self.subTest(old=old):
                self.assertFalse(self.verify(self.rows.replace(old,new)))
        self.assertFalse(self.verify(self.rows.splitlines()[0]))

    def test_starter_never_accepts_extra_or_async_peer(self):
        peer = self.rows.splitlines()[0]
        for rows in (peer, self.rows, "", peer.replace("quorum","async"), peer.replace("sbi_b","sbi_c")):
            with self.subTest(rows=rows):
                self.assertEqual(ha.verify_receivers(self.pods,lambda _:rows,"shop-pg",self.cores[:1],True),rows==peer)
        pool = mock.Mock(data={},cfg=dict(starter=True))
        with self.assertRaisesRegex(ValueError,"requires synchronous"):
            ha.install(pool,dict(database={},operation="a"*32),None,False)
        pool.call.assert_not_called()

    def test_misplaced_receiver(self):
        with self.assertRaisesRegex(ValueError, "unexpected node"):
            ha.verify_receivers(self.pods, None, "shop-pg", self.cores[::-1], True)

    def test_reject_unpaused_or_wrong_project(self):
        pool = mock.Mock(data={"paused":False}, app="shop", ns="lab")
        with self.assertRaisesRegex(ValueError, "binding"):
            ha.install(pool, {"database":{}, "operation":"a"*32}, None, True)
        pool.call.assert_not_called()

    def test_warm_peer_gates_app_start_on_persistent_activation(self):
        call=mock.Mock(return_value=b'{"spec":{"podCIDR":"10.42.1.0/24"}}')
        record=dict(name="shop",project="https://app.example.test",database=dict(services=dict(shared=True)))
        with mock.patch.object(ha.elastic_host,"create") as create, mock.patch.object(ha,"wait"):
            ha.standby(call,"shop-pg-b",self.cores[0],"owner","keys","source","123",True,
                       starter=True,warm=(record,{"name":"node-a"},"shop-pg-g1"))
        manifest=create.call_args.kwargs["spec"]["template"]
        pod=manifest["spec"]
        self.assertIn("wal_receiver_timeout="+ha.STARTER_TIMEOUT,pod["initContainers"][1]["command"])
        self.assertEqual([c["name"] for c in pod["initContainers"]],["prepare","postgres","await-election"])
        self.assertIn("/store/active",pod["initContainers"][-1]["command"][-1])
        self.assertTrue(pod["initContainers"][-1]["volumeMounts"][0]["readOnly"])
        self.assertEqual(pod["volumes"][0]["hostPath"]["path"],str(ha.pg.ROOT/"owner"/"shop-pg-g1"))
        self.assertEqual(manifest["metadata"]["labels"],{"sbi-standby":"shop-pg-b","sbi-writer":"shop-pg-g1"})

    def test_receiver_timeout_is_opt_in(self):
        for starter in (True,False):
            with mock.patch.object(ha.elastic_host,"create") as create:
                ha.standby(mock.Mock(),"shop-pg-b",self.cores[0],"owner","keys","source","123",True,starter=starter)
                pod = create.call_args.kwargs["spec"]["template"]["spec"]
                command = pod["containers"][0]["command"]
                self.assertEqual("wal_receiver_timeout="+ha.LEGACY_TIMEOUT in command,starter)

    def test_sql_uses_stdin(self):
        call = mock.Mock(return_value=b"t\n")
        self.assertEqual(ha.sql(call, "shop-pg", "postgres", "SELECT 'secret'"), "t")
        self.assertNotIn("secret", str(call.call_args.args))
        self.assertIn(b"secret", call.call_args.kwargs["body"])
