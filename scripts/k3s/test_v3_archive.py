import base64
import gzip
import hashlib
import json
from pathlib import Path
import struct
import tempfile
from unittest import TestCase, mock

import v3_archive as arch


class Archive(TestCase):
    def setUp(self):
        temp=tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.repo=Path(temp.name)
        self.meta=dict(path="/store/backups/g1-sample",node="A",generation=1,
                       timeline=2,endLSN="0/1000010",system="11",sha256="c"*64)
        self.record=dict(database=dict(failover=dict(anchor=dict(name="A"),generation=1,primary="shop-pg")))
        self.flush="0/1000020"
        self.size=16777216
        self.address=self.size
        self.base=gzip.compress(b"sample")
        for target,effect in (("v3_archive.core_pg.sql",self.sql),("v3_archive._remote",self.remote)):
            patch=mock.patch(target,side_effect=effect)
            patch.start()
            self.addCleanup(patch.stop)
        arch.export(None,self.record,self.repo,self.meta)

    def sql(self,call,name,user,query):
        if "pg_switch_wal" in query:
            self.flush="0/2000000"
        return "11|00000002|"+self.flush

    def remote(self,call,writer,record,script,*args):
        if "pg_verifybackup" in script:
            return (str(len(self.base))+"\n"+hashlib.sha256(self.base).hexdigest()).encode()
        if "dd if" in script:
            return base64.b64encode(self.base)
        if "pg_wal" in script:
            raw=struct.pack("<2xHIQ8xQII",2,2,self.address,11,self.size,8192).ljust(self.size,b"\0")
            return hashlib.sha256(raw).hexdigest().encode()+b"\n"+base64.b64encode(gzip.compress(raw,1))

    def archive(self):
        return arch.archive(None,self.record,self.repo,self.meta,switch=True)

    def test_switch_and_recheck(self):
        self.assertEqual(arch.archive(None,self.record,self.repo,self.meta)["segments"],0)
        result=self.archive()
        self.assertEqual(result["segments"],1)
        self.assertEqual(self.archive(),result)
        self.assertEqual(arch.verify(self.repo,self.meta),result)
        wal=next((self.repo/"wal").iterdir())
        with wal.open("r+b") as f:
            f.write(b"bad")
        with self.assertRaises(ValueError):
            arch.verify(self.repo,self.meta)
        wal.unlink()
        with self.assertRaises(FileNotFoundError):
            self.archive()

    def test_recycled_and_wrong_term(self):
        self.address=2*self.size
        with self.assertRaisesRegex(ValueError,"recycled"):
            self.archive()
        self.record["database"]["failover"]["generation"]+=1
        with self.assertRaisesRegex(ValueError,"retired"):
            self.archive()

    def test_extra_wal_or_tampered_base(self):
        orphan=self.repo/"wal"/"000000020000000000000001"
        orphan.touch()
        with self.assertRaises(ValueError):
            arch.verify(self.repo,self.meta)
        orphan.unlink()
        (self.repo/"base.tar.gz").write_bytes(b"bad")
        with self.assertRaises(ValueError):
            arch.verify(self.repo,self.meta)

    def test_segment_wrap(self):
        self.assertEqual(arch._name(3,2**32,self.size),"000000030000000100000000")

    def test_upload(self):
        call=mock.Mock(side_effect=[b"bad",hashlib.sha256(self.base).hexdigest().encode(),b"",hashlib.sha256(self.base).hexdigest().encode()])
        arch.upload(call,"restore",self.repo/"base.tar.gz","/work/base.tar.gz")
        self.assertEqual(call.call_args_list[0].kwargs["body"],self.base)

    def test_lost_publish_reply_reuses_same_boundary(self):
        digest=hashlib.sha256(self.base).hexdigest().encode()
        call=mock.Mock(side_effect=[digest,RuntimeError("lost response"),b"",digest])
        arch.upload(call,"restore",self.repo/"base.tar.gz","/work/base.tar.gz")
        self.assertEqual(call.call_args_list[1],call.call_args_list[2])
        self.assertEqual(call.call_args_list[1].args[-2:],("0",str(len(self.base))))
