import base64
from pathlib import Path
import sys
import unittest
from unittest.mock import Mock, patch

from aliyun_delivery import Assistant, upload

P = dict(profile="test", name="shop", region="cn-wulanchabu", bucket="sbi-test")
KEY = dict(AccessKeyId="id", AccessKeySecret="secret")


def result(**kwargs):
    row = dict(InvokeId="t-test", CommandId="c-test", InstanceId="i-test", ExitCode=0, Dropped=0,
               InvocationStatus="Success", Output=base64.b64encode(b"  ok\n").decode())
    row.update(kwargs)
    return dict(RequestId="req", Invocation=dict(TotalCount=1, InvocationResults=dict(InvocationResult=[row])))


START = dict(RequestId="req", InvokeId="t-test", CommandId="c-test")


class AssistantTests(unittest.TestCase):
    @patch("aliyun_delivery.time.sleep")
    def test_run_once(self, sleep):
        run = Mock(side_effect=[START, result(InvocationStatus="Running"), result()])
        self.assertEqual(Assistant(P, run).execute("i-test", "echo ok"), "ok")
        self.assertEqual([c.args[0][2] for c in run.call_args_list],
                         ["RunCommand", "DescribeInvocationResults", "DescribeInvocationResults"])
        args = run.call_args_list[0].args[0]
        self.assertEqual(base64.b64decode(args[args.index("--CommandContent")+1]), b"echo ok")
        self.assertEqual(args[args.index("--KeepCommand")+1], "false")
        sleep.assert_called_once()

    def test_reject_untrusted(self):
        for fields in (dict(InstanceId="i-other"), dict(InvokeId="t-other"), dict(CommandId="c-other"),
                       dict(InvocationStatus="Failed"), dict(Dropped=1), dict(ExitCode=1), dict(Output="*")):
            with self.subTest(fields=fields), self.assertRaises(ValueError):
                Assistant(P, Mock(side_effect=[START, result(**fields)])).execute("i-test", "true")
        run = Mock()
        with self.assertRaises(ValueError):
            Assistant(P, run).execute("i-test", "a"*20000)
        run.assert_not_called()

    def test_redact(self):
        with self.assertRaisesRegex(ValueError, "^Cloud Assistant RunCommand failed or uncertain$"):
            Assistant(P, Mock(side_effect=RuntimeError("secret"))).execute("i-test", "true")

    def test_upload(self):
        sdk = Mock()
        public, internal = Mock(), Mock()
        sdk.Bucket.side_effect = [public, internal]
        public.put_object_from_file.return_value.status = 200
        host = "https://sbi-test.oss-cn-wulanchabu-internal.aliyuncs.com/"
        internal.sign_url.side_effect = lambda method, path, ttl, slash_safe: host + path + "?signed"
        with patch.dict(sys.modules, oss2=sdk):
            url = upload(P, KEY, Path(__file__))
        self.assertTrue(url.startswith(host + "sbi-bootstrap/shop/"))
        path = public.put_object_from_file.call_args.args[0]
        internal.sign_url.assert_called_once_with("GET", path, 900, slash_safe=True)
        sdk.AuthV4.assert_called_once_with("id", "secret")

    def test_reject_public_url(self):
        sdk = Mock()
        sdk.Bucket.return_value.put_object_from_file.return_value.status = 200
        sdk.Bucket.return_value.sign_url.return_value = "https://malicious.invalid?secret"
        with patch.dict(sys.modules, oss2=sdk), self.assertRaisesRegex(ValueError, "^OSS upload or private URL signing failed$"):
            upload(P, KEY, Path(__file__))
