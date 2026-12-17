import json
import unittest
from unittest.mock import patch
import ess_firewall as fw
import compute


class PeerTests(unittest.TestCase):
    @patch.object(fw.subprocess, "run")
    def test_scoped_atomic_set(self, run):
        name = fw.set_name("cluster")
        row = dict(name=name, type="ipv4_addr", flags=["timeout"])
        run.return_value.stdout = json.dumps({"nftables": [{"set": row}]})
        fw.refresh("cluster", "10.0.1.44", ["10.0.1.45"])
        self.assertEqual(run.call_args.kwargs["input"].decode(),
                         f"flush set inet sbi_private {name}\nadd element inet sbi_private {name} {{ 10.0.1.45 timeout 30m }}\n")
        fw.refresh("cluster", "10.0.1.44", [])
        self.assertEqual(run.call_args.kwargs["input"].decode(), f"flush set inet sbi_private {name}\n")
        run.reset_mock()
        for peers in (["10.0.1.44"], ["8.8.8.8"], ["10.0.1.45"]*2, ["10.0.1.45; drop"]):
            with self.assertRaises(ValueError):
                fw.refresh("cluster", "10.0.1.44", peers)
        run.assert_not_called()

    @patch.object(fw, "refresh")
    def test_membership_drift(self, refresh):
        pool = object.__new__(compute.Pool)
        pool.cfg = dict(cluster="cl", anchor=dict(ip="10.0.1.44"))
        pool.data = dict(workers=[dict(id="i-123", ip="10.0.1.45")])
        pool.group = unittest.mock.Mock(spec=compute.ess.ESS)
        pool.manage_peers = True
        pool.group.inspect_worker.return_value = dict(status="Running", ip="10.0.1.46")
        with self.assertRaises(ValueError):
            pool.refresh_peers()
        refresh.assert_not_called()
        pool.refresh_peers(exclude="i-123")
        refresh.assert_called_once_with("cl", "10.0.1.44", [])
