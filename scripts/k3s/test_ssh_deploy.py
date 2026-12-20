import base64
import json
from pathlib import Path
import subprocess
import tempfile
import threading
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import ssh_deploy as s

KEY='-----BEGIN OPENSSH PRIVATE KEY-----\n'+'sensitive'*30
S3=dict(bucket='example-bucket',region='cn-hangzhou',endpoint='https://oss.example.org',
        accessKeyId='example-token',secretAccessKey='secret-string')
PLAN=dict(action='plan',host='10.0.0.7',port=22,user='root',name='shop',fingerprint='SHA256:'+'A'*43,
          origin='https://shop.example.org',privateKey=KEY,s3=S3)


class SSH(unittest.TestCase):
    def setUp(self):
        folder=tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        root=Path(folder.name)
        self.args=SimpleNamespace(state=root,socket=root/'sock',digest='a'*64,
                                   excluded={'10.0.0.5'},bundle=root,arch='amd64')
        self.console=s.Console(self.args)

    def plan(self):
        with patch.object(s,'connect') as ssh:
            ssh.return_value.__enter__.return_value.return_value='worker'
            result=self.console.request(PLAN)
        self.assertFalse(result['ready'])
        for value in [KEY,S3['accessKeyId'],S3['secretAccessKey']]:
            self.assertNotIn(value,json.dumps(result)+self.console.file.read_text())
        return dict(action='apply',name='shop',approval=result['projects'][0]['approval'],privateKey=KEY,s3=S3)

    def test_address_guard(self):
        for ip in ('0.0.0.0','169.254.169.254','127.0.0.1','10.0.0.5','100.100.100.200',
                   '224.0.0.1','192.0.2.1','-oProxyCommand=sh','::1','localhost'):
            with self.assertRaises(ValueError):
                s.destination(ip,22,self.args.excluded)
        s.destination('10.1.0.5',2222,set())

    def test_keyscan_banner_and_changed_host(self):
        raw=base64.b64encode(b'\0\0\0\x0bssh-ed25519\0\0\0\x20'+b'0'*32)
        output=b'# 10.0.0.7:22 SSH-server\n10.0.0.7 ssh-ed25519 '+raw+b'\n'
        with patch.object(s.subprocess,'run',return_value=SimpleNamespace(stdout=output)):
            fp,known=s.scan('10.0.0.7',22)
            self.assertRegex(fp,s.FINGERPRINT)
            self.assertNotIn(b'#',known)
            with self.assertRaisesRegex(s.Rejected,'fingerprint'):
                self.console.request(PLAN)

    def test_binds_inputs_and_one_host(self):
        req=self.plan()
        for update in ({'name':'other'},{'name':'other','host':'10.0.0.8'}):
            with self.assertRaisesRegex(s.Rejected,'already bound'):
                self.console.request(dict(PLAN,**update))
        with self.assertRaisesRegex(s.Rejected,'Offline'):
            self.console.request(req)
        with patch.object(self.console,'ready',return_value=True):
            for update in ({'s3':dict(S3,bucket='different')},{'approval':'wrong'},{'privateKey':KEY+'x'}):
                with self.assertRaisesRegex(s.Rejected,'expired'):
                    self.console.request(dict(req,**update))
            with patch.object(s.time,'time',return_value=9999999999),self.assertRaises(s.Rejected):
                self.console.request(req)

    def test_succeeds_only_after_health(self):
        req=self.plan()
        finished=threading.Event()
        original=self.console.execute
        def execute(*args):
            try: original(*args)
            finally: finished.set()
        with patch.object(self.console,'ready',return_value=True),patch.object(self.console,'execute',execute), \
                patch.object(s,'connect'),patch.object(s,'install',return_value='a'*36), \
                patch.object(s,'inspect',side_effect=TimeoutError('private input')):
            self.console.request(req)
            self.assertTrue(finished.wait(2))
        status=self.console.status()
        self.assertEqual(status['projects'][0]['phase'],'unhealthy')
        self.assertNotIn('private input',json.dumps(status))
        self.assertNotIn('approval',json.dumps(status))

    def test_shell_and_s3_transport(self):
        payload=self.args.state/'tmp'
        payload.write_bytes(b'payload')
        def remote(cmd,**options):
            self.assertNotIn(S3['secretAccessKey'],cmd)
            subprocess.run(['bash','-n'],input=cmd.encode(),check=True)
            if 'hostname |' in cmd:
                return 'worker'
            if 'k3s kubectl get ns' in cmd:
                self.assertEqual(json.loads(options['data']),s.storage('shop',S3))
                return 'a'*36
            if 'aliyun_host.py' in cmd:
                self.assertTrue(options['v3_install'])
                return 'installed'
        with patch.object(s,'package',return_value=payload):
            self.assertEqual(s.install(self.args,remote,dict(PLAN,hostname='worker'),s.storage('shop',S3)),'a'*36)

    def test_only_v3_install_maps_remote_exit_status(self):
        with tempfile.TemporaryFile() as fd, patch.object(s.os, "memfd_create", create=True,
                side_effect=lambda _:s.os.dup(fd.fileno())), patch.object(s, "scan",
                return_value=(PLAN["fingerprint"],b"public")), patch.object(s.subprocess, "run",
                return_value=SimpleNamespace(returncode=71,stdout=b"sensitive")), s.connect(
                PLAN,KEY,self.args.state) as run:
            with self.assertRaises(s.aliyun_host.DeploymentFailure) as ctx:
                run("install",v3_install=True)
            self.assertEqual(str(ctx.exception),s.aliyun_host.FAILURES[71])
            with self.assertRaises(s.Rejected):
                run("preflight")

    def test_pem_and_redacted_preflight_reasons(self):
        pem = "-----BEGIN RSA PRIVATE KEY-----\r\n" + "sensitive"*32 + "\r\n-----END RSA PRIVATE KEY-----"
        def result(rc):
            return SimpleNamespace(returncode=rc, stdout=b"sensitive", stderr=b"sensitive")
        with tempfile.TemporaryFile() as fd, patch.object(s.os, "memfd_create", create=True,
                side_effect=lambda _:s.os.dup(fd.fileno())), patch.object(s, "scan",
                return_value=(PLAN["fingerprint"], b"public")), patch.object(s.subprocess, "run") as call, \
                s.connect(PLAN, pem, self.args.state) as run:
            for rc, reason in [(93, "Existing K3s"), (94, "20 GiB"), (95, "3 GiB"), (96, "Docker")]:
                call.return_value=result(rc)
                with self.assertRaisesRegex(s.CheckFailure, reason) as err:
                    s.preflight(run)
                self.assertNotIn("sensitive", str(err.exception))
            call.return_value=SimpleNamespace(returncode=100, stdout=b"RAM 1894400 819200\n", stderr=b"sensitive")
            with self.assertRaisesRegex(s.CheckFailure, "Free 224 MiB") as err:
                s.preflight(run,worker=True)
            self.assertNotIn("sensitive", str(err.exception))
            for code, reason in [(1, "Cannot read"), (0, "SSH login")]:
                call.side_effect=[result(255), result(code)]
                with self.assertRaisesRegex(s.CheckFailure, reason) as err:
                    s.preflight(run)
                self.assertNotIn("sensitive", str(err.exception))
                self.assertEqual(call.call_args.args[0][0], "ssh-keygen")

    def test_restart_invalidates_approval(self):
        self.plan()
        other=s.Console(self.args)
        self.assertNotIn('approval',other.status()['projects'][0])


if __name__=='__main__':
    unittest.main()
