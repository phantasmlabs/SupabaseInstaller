import runpy
import unittest
from pathlib import Path


settings = runpy.run_path(str(Path(__file__).resolve().parents[2]/"deploy/install-starter-ha.py"))["settings"]


class EnrollmentPolicy(unittest.TestCase):
    def setUp(self):
        self.argv = ["--project","shop","--cluster","id","--server","172.25.162.235",
                     "--operation","a"*32,"--digest","b"*64,"--bundle","/opt/offline"]
        self.link = {"addr_info":[dict(local=self.argv[5],prefixlen=20)]}

    def test_only_attached_private_network_no_preauthorized_hosts(self):
        project, policy = settings(self.argv, [self.link, {"addr_info":[dict(local="10.1.2.3",prefixlen=8)]}])
        self.assertEqual(project,"shop")
        self.assertEqual(policy["autoCIDRs"],["172.25.160.0/20"])
        self.assertEqual(policy["hosts"],[])

    def test_reject_missing_ambiguous_or_overbroad_identity(self):
        for links in ([],[self.link,self.link],[{"addr_info":[dict(local=self.argv[5],prefixlen=8)]}]):
            with self.assertRaises(ValueError):
                settings(self.argv,links)
        for argv in (self.argv+["--server","10.0.0.1"],["--project","../other"]+self.argv[2:]):
            with self.assertRaises(ValueError):
                settings(argv,[self.link])
