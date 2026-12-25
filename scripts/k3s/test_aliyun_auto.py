import base64
import json
from pathlib import Path
import subprocess
import tempfile
import unittest
from test_supabase_sql import use_sql_fixture
from unittest.mock import patch

import aliyun_auto as auto
import aliyun_boot as boot
import test_aliyun_inventory as fixtures


class Flow(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        use_sql_fixture(self, Path(tmp.name))
        self.root = Path(tmp.name).resolve()
        self.inv = fixtures.DiscoveryTest()
        self.inv.setUp()
        self.calls = []
        self.stacks = {}
        self.fail = None
        self.key = patch.object(auto, "public_key", return_value="ssh-rsa AAAA")
        self.key.start()
        self.addCleanup(self.key.stop)

    def run_cli(self, argv):
        self.calls.append(argv)
        act = argv[2]
        params = dict(zip(argv[3::2], argv[4::2]))
        if act == "ValidateTemplate":
            self.assertIn("Resources",json.loads(params["--TemplateBody"]))
            return dict(RequestId="validate")
        if act == "DescribeInstanceRamRole":
            return dict(RequestId="r", TotalCount=int(self.fail == act))
        if act == "JoinSecurityGroup":
            self.assertEqual(params["--InstanceId"], "i-host")
            self.assertEqual(params["--SecurityGroupId"], "sg-project")
            self.inv.anchor["SecurityGroupIds"]["SecurityGroupId"].append("sg-project")
            if self.fail == act:
                raise ValueError("dropped")
            return dict(RequestId="r")
        if act == "CreateStack":
            name = params["--StackName"]
            self.stacks[name] = json.loads(params["--TemplateBody"])
            if self.fail == act:
                raise ValueError("dropped")
            return dict(RequestId="r", StackId=name)
        if act == "GetStack":
            name = params["--StackId"]
            template = self.stacks[name]
            data = dict(VpcId="vpc-abc", VSwitchId="vsw-abc", SecurityGroupId="sg-project",
                        DataAId="i-host", DataAIp="10.1.1.3")
            outputs = [dict(OutputKey=k, OutputValue=data.get(k, item["Value"]))
                       for k,item in template["Outputs"].items()]
            return dict(RequestId="r", StackId=name, StackName=name, Status="CREATE_COMPLETE", Outputs=outputs)
        if act == "CreateAccessKey":
            if self.fail == act:
                raise ValueError("dropped")
            return dict(RequestId="r", AccessKey=dict(Status="Active",AccessKeyId="ak",AccessKeySecret="hidden"))
        return self.inv.run_cli(argv)

    def cli(self, action, *flags):
        args = auto.parser().parse_args([action, "--state", str(self.root), *flags])
        return auto.execute(args, self.run_cli)

    def plan(self, *args):
        return self.cli("plan", "--name", "shop", "--region", fixtures.REGION, "--profile", "test",
                        "--origin","https://shop.test", "--budget","900", *args)

    def apply(self, report):
        with patch.object(boot,"package"), patch.object(boot,"probe"), patch.object(boot,"check_group"), patch.object(boot,"connect_controller"), \
                patch.object(boot,"install",return_value=("cluster","ssh-rsa AAAA")):
            return self.cli("apply","--approve",report["approval"],"--digest","a"*64,"--bundle","offline")

    def test_approval_price_expiry(self):
        report=self.plan()
        self.assertEqual(report["plan"]["peakCents"],345)
        self.assertTrue(all(c[2].startswith(("Get","Describe","Validate")) for c in self.calls))
        with self.assertRaisesRegex(ValueError,"approval"):
            self.apply(dict(report,approval="wrong"))
        with patch.object(auto.time,"time",return_value=report["plan"]["expires"]):
            with self.assertRaisesRegex(ValueError,"expired"):
                self.apply(report)
        self.inv.price["OriginalPrice"]="2.22"
        with self.assertRaisesRegex(ValueError,"price"):
            self.apply(report)
        with self.assertRaisesRegex(ValueError,"budget"):
            self.apply(self.plan("--budget","1"))
        self.assertFalse(self.stacks)

    def test_new_and_replay(self):
        report=self.plan("--mode","elastic")
        result=self.apply(report)
        self.assertTrue(result["installed"])
        self.assertFalse(result["purchasesEnabled"])
        self.assertEqual(self.apply(report),result)
        self.assertEqual(sum(c[2]=="CreateStack" for c in self.calls),2)
        self.assertTrue(self.cli("status")["completed"])
        self.assertNotIn("hidden",json.dumps(self.cli("status")))
        self.assertEqual((self.root/"storage.json").stat().st_mode & 0o777,0o600)
        with self.assertRaisesRegex(ValueError,"deployment started"):
            self.plan()

    def test_adopt(self):
        report=self.plan("--existing","i-host","--mode","ha")
        self.assertEqual(report["plan"]["nodes"],["data-b","data-c","app-a"])
        self.apply(report)
        resources=self.stacks["sbi-shop-base"]["Resources"]
        self.assertNotIn("AnchorNetwork",resources)
        self.assertEqual(sum(c[2]=="JoinSecurityGroup" for c in self.calls),1)
        role=self.stacks["sbi-shop-workers"]["Resources"]["ControllerBinding"]
        self.assertEqual(role["Properties"]["InstanceIds"], ["i-host"])
        self.assertNotIn("DataA",resources)
        self.assertNotIn("sg-abc",json.dumps(resources))
        self.assertFalse(any(c[2] in ("DeleteInstance","ExecuteScalingRule","StopInstance") for c in self.calls))

    def test_preserve_role_and_resume_network(self):
        report=self.plan("--existing","i-host")
        self.fail="JoinSecurityGroup"
        with self.assertRaisesRegex(ValueError,"dropped"):
            self.apply(report)
        self.fail="DescribeInstanceRamRole"
        with self.assertRaisesRegex(ValueError,"existing instance role"):
            self.apply(report)
        self.assertEqual(sum(c[2]=="JoinSecurityGroup" for c in self.calls),1)
        self.assertNotIn("sbi-shop-workers",self.stacks)

    def test_zero_new_hosts(self):
        report=self.plan("--existing","i-host","--max-workers","0","--budget","0")
        self.assertEqual(report["plan"]["fixedCents"],0)
        self.apply(report)
        self.assertEqual(set(self.stacks["sbi-shop-base"]["Resources"]), {"Bucket", "StorageUser"})
        self.assertFalse(any(c[2] in ("DescribeAvailableResource","DescribePrice") for c in self.calls))
        self.assertEqual(len(self.stacks),1)

    def test_uncertain(self):
        report=self.plan()
        self.fail="CreateStack"
        with self.assertRaisesRegex(ValueError,"dropped"):
            self.apply(report)
        self.fail="CreateAccessKey"
        with self.assertRaisesRegex(ValueError,"dropped"):
            self.apply(report)
        with self.assertRaisesRegex(ValueError,"uncertain"):
            self.apply(report)
        tokens=[c[c.index("--ClientToken")+1] for c in self.calls if c[2]=="CreateStack"]
        self.assertEqual(len(tokens),2)
        self.assertEqual(len(set(tokens)),1)
        self.assertEqual(sum(c[2]=="CreateAccessKey" for c in self.calls),1)

    def test_real_openssl_delivery(self):
        private=self.root/"rsa"
        subprocess.run(["openssl","genrsa","-out",str(private),"3072"],check=True,stderr=subprocess.DEVNULL)
        der=subprocess.check_output(["openssl","pkey","-in",str(private),"-pubout","-outform","DER"])
        ciphertext=boot.seal(base64.b64encode(der).decode(),"sensitive")
        shell=boot.decrypt(ciphertext).replace("/opt/sbi/.delivery",str(private))
        self.assertNotIn("sensitive",shell)
        self.assertEqual(subprocess.check_output(["bash","-ec",shell]),b"sensitive")

    def test_private_elastic_bootstrap(self):
        from unittest.mock import Mock
        self.plan("--mode","elastic")
        p=json.loads((self.root/"plan.json").read_text())
        archive=self.root/"payload.tar"
        archive.write_bytes(b"non-secret bundle")
        private=self.root/"delivery"
        subprocess.run(["openssl","genrsa","-out",str(private),"3072"],check=True,stderr=subprocess.DEVNULL)
        der=subprocess.check_output(["openssl","pkey","-in",str(private),"-pubout","-outform","DER"])
        key=base64.b64encode(der).decode()
        cluster="11111111-2222-3333-4444-555555555555"
        calls=[]
        def invoke(instance,script,timeout=300):
            self.assertNotIn("storage-secret",script)
            self.assertNotIn("storage-account",script)
            self.assertNotIn("PRIVATE KEY",script)
            subprocess.run(["bash","-n"],input=script.encode(),check=True)
            calls.append((instance,script))
            if "hostname | tr" in script:
                return instance
            if "openssl pkey -in .delivery" in script:
                return key
            if "kubectl get ns" in script:
                return cluster
            if "openssl pkeyutl -encrypt" in script:
                return "A"*512
            if "ssh-keygen -y" in script:
                return "ssh-rsa AAAA"
            if "aliyun_host.py" in script:
                return "installed"
            self.assertIn("bootstrap.sh join-",script)
            return ""
        outputs={host.title().replace("-","")+"Id":"i-"+str(i) for i,host in enumerate(p["nodes"])}
        outputs["DataAIp"]="10.0.0.1"
        client=Mock(execute=invoke)
        with patch.object(boot.aliyun_delivery,"upload",return_value="https://private.example/installer?s=1&b=2"):
            result=boot.install(p,outputs,client,dict(AccessKeyId="storage-account",
                                AccessKeySecret="storage-secret"),archive,"a"*64)
        self.assertEqual(result,(cluster,"ssh-rsa AAAA"))
        for role,targets in (("init",["i-0"]),("join-server",["i-1","i-2"]),("join-agent",["i-3","i-4"])):
            self.assertEqual([i for i,cmd in calls if "bootstrap.sh "+role in cmd],targets)
        self.assertEqual(len([s for _,s in calls if "server/agent-token" in s]),2)
