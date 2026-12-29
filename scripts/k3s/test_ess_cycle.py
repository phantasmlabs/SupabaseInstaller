import unittest
from unittest.mock import Mock, patch
import ess_cycle as cycle
import ess_firewall as fw
import json


class ColdCycle(unittest.TestCase):
    def test_authorization_cannot_be_replayed(self):
        pool = Mock(cfg=dict(maxNodes=2,minNodes=1,proactive=True,workers=[],ecs=dict(maxHourlyCents=116)),
                    data=dict(month=cycle.c.timestamp(123),workers=[],pending=None,reserved=86304,
                              events=[dict(action="removing-complete")]))
        self.assertEqual(cycle.ceiling(pool,172608,123),172608)
        for changes in (dict(reserved=172608), dict(pending={"action":"creating"}),
                        dict(workers=[{}]), dict(purchases=False),dict(events=[]),dict(limits={"maxNodes":1})):
            with patch.dict(pool.data,changes),self.assertRaises(ValueError):
                cycle.ceiling(pool,172608,123)

    @patch.object(fw.subprocess,"check_output",return_value=b'[{"ifname":"eth0","addr_info":[{"local":"10.0.1.44"}]}]')
    @patch.object(fw,"_nft")
    def test_rule_scope_and_cleanup(self,nft,ip):
        nft.return_value = 'hook input\niifname "eth0" tcp dport {6443,10250} drop\niifname "eth0" udp dport 8472 drop'
        fw.install("cluster","10.0.1.44")
        batch=nft.call_args.kwargs["batch"]
        self.assertIn("ip daddr 10.0.1.44 tcp dport { 6443, 10250 }",batch)
        self.assertIn("udp dport 8472",batch)
        self.assertNotIn("2379",batch)
        self.assertNotIn("add element",batch)
        nft.return_value=json.dumps({"nftables":[{"rule":{"comment":fw.set_name("cluster")+"_"+k,
                                "handle":i}} for i,k in enumerate(["tcp","udp","other"],1)]})
        fw.uninstall("cluster")
        self.assertNotIn("handle 3",nft.call_args.kwargs["batch"])
        nft.return_value='{"nftables":[]}'
        with self.assertRaises(ValueError):
            fw.uninstall("cluster")

    @patch.object(cycle.c.nodes, "discover")
    def test_expiry_only_before_first_authenticated_connection(self, discover):
        anchor = dict(name="server", uid="original", ip="10.0.0.1")
        discover.return_value = [dict(anchor, ready=True, schedulable=True, control=True)]
        worker = dict(id="i-test", name="worker", started=1, ip="10.0.0.2")
        pending = dict(action="joining", worker=worker)
        pool = Mock(cfg=dict(anchor=anchor, cluster="cluster"), data=dict(pending=pending, workers=[]))
        cloud = Mock(identity_anchor=anchor["ip"])
        cloud.node_name.return_value = "worker"
        cloud.check_group.return_value = {"TotalCapacity": 0}
        cloud.has_pin.return_value = True
        self.assertFalse(cycle.expire_untrusted(pool, cloud, 400))
        cloud.has_pin.return_value = False
        self.assertFalse(cycle.expire_untrusted(pool, cloud, 300))
        with patch.dict(worker, ip=anchor["ip"]), self.assertRaises(ValueError):
            cycle.expire_untrusted(pool, cloud, 400)
        cloud.remove_worker.assert_not_called()
        cloud.remove_worker.side_effect = [False, True]
        self.assertEqual(cycle.expire_untrusted(pool, cloud, 401), "release-untrusted")
        self.assertIsNotNone(pool.data["pending"])
        self.assertEqual(cycle.expire_untrusted(pool, cloud, 412), "identity-timeout-released")
        self.assertIsNone(pool.data["pending"])
        pool.event.assert_called_once_with("removing-complete", worker, 412)
