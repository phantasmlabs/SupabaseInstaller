import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import installer_fleet as fleet
import installer_fleet_peer as peer
from installer_host import Stop, digest


class FleetTests(unittest.TestCase):
    def test_exact_legacy_unit(self):
        template = (Path(__file__).resolve().parents[2]/"deploy"/fleet.PRIMARY).read_text()
        root = "/usr/local/lib/sbi/fleet-UN21bE54/scripts/k3s"
        old = template.replace(fleet.STANDARD,root).replace("HOME=/tmp","HOME=/var/lib/sbi/v3/%i")
        self.assertEqual(fleet.legacy(template,old),Path(root))
        for altered in (old+"ExecStartPost=/bin/true\n",old.replace(root,root+"/.."),
                        old.replace("watch","run"),old.replace("join.env","other.env"),
                        old.replace("UN21bE54","../../tmp")):
            with self.assertRaises(Stop):
                fleet.legacy(template,altered)

    def test_remote_content_and_no_overwrite(self):
        with tempfile.TemporaryDirectory() as tmp, patch.object(peer,"trusted",side_effect=lambda p,*a:p):
            base = Path(tmp)
            unit,folder = base/"peer.service",base/"code"
            package = dict(unit="approved",directory=str(folder),code={"v3.py":"YQ=="})
            pin = digest(package)
            with patch.object(peer,"command"):
                with self.assertRaises(ValueError):
                    peer.install(package,folder,unit,"0"*64)
                self.assertFalse(folder.exists())
                peer.install(package,folder,unit,pin)
                self.assertEqual(digest(peer.snapshot(folder,unit)),pin)
                (folder/"v3.py").write_text("changed")
                self.assertNotEqual(digest(peer.snapshot(folder,unit)),pin)
                with self.assertRaises(FileExistsError):
                    peer.install(package,folder,unit,pin)
                self.assertEqual((folder/"v3.py").read_text(),"changed")
