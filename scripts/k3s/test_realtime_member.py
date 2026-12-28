import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest

import realtime_member as member


@unittest.skipUnless(shutil.which("sha256sum"),"requires container-compatible sha256sum")
class Recovery(unittest.TestCase):
    def setUp(self):
        temp=tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root=Path(temp.name)
        files={name:os.urandom(32) for name in member.FILES}
        for name,content in files.items():
            (self.root/name).write_bytes(content)
        self.state=dict(members={"a":dict(name="peer")},fingerprints={"a":member.fingerprint(files)})
        self.status=self.root/"status"
        self.status.write_text("parked initial 1\n")

    def call(self,*args,timeout):
        script,*params=args[args.index("-ec")+1:]
        return subprocess.check_output(["sh","-ec",script.replace("cd /tmp/rt","cd ."),*params],
                                       timeout=timeout,cwd=self.root,stderr=subprocess.PIPE)

    def test_single_admission(self):
        current=member.inspect(self.call,self.state,"a")
        term="a"*64
        member.resume(self.call,self.state,"a",term,current)
        permit=self.root/"resume"
        self.assertEqual(permit.read_text(),"initial "+term+"\n")
        with self.assertRaises(subprocess.CalledProcessError):
            member.resume(self.call,self.state,"a","b"*64,current)
        permit.unlink()
        (self.root/("used-"+term)).mkdir()
        with self.assertRaises(subprocess.CalledProcessError):
            member.resume(self.call,self.state,"a",term,current)

    def test_parked_state_and_keys_rechecked_at_release(self):
        current=member.inspect(self.call,self.state,"a")
        self.status.write_text("parked initial 137\n")
        with self.assertRaises(ValueError):
            member.inspect(self.call,self.state,"a")
        with self.assertRaises(subprocess.CalledProcessError):
            member.resume(self.call,self.state,"a","a"*64,current)
        self.status.write_text(current+"\n")
        (self.root/"cookie").write_bytes(os.urandom(32))
        with self.assertRaises(subprocess.CalledProcessError):
            member.resume(self.call,self.state,"a","a"*64,current)
        self.assertFalse((self.root/"resume").exists())
