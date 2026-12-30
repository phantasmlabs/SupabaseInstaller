import json
from pathlib import Path
import tempfile
import unittest

import v3_profile as profiles


EXAMPLES = Path(__file__).resolve().parents[2]/"docs/examples"


class Profile(unittest.TestCase):
    def test_examples(self):
        for mode in ("single","ha","elastic"):
            path = EXAMPLES/("v3-"+mode+".json")
            for action in ("install","plan","evolve","preview"):
                args = profiles.expand([action,"--profile",str(path),"--state=/tmp/shop",
                                        "--authorize-cluster","uid","--kubeconfig","/k"])
                self.assertEqual(args[:7],[action,"--state","/tmp/shop","--authorize-cluster","uid","--kubeconfig","/k"])
                self.assertEqual("--single" in args,mode=="single")
                self.assertEqual(args[args.index("--application-node")+1],"data-a" if mode=="single" else "app-a")
                self.assertEqual(args.count("--replica-node"),0 if mode=="single" else 2)
                self.assertEqual(args.count("--reader-node"),2 if mode=="elastic" else 0)
                self.assertEqual("--read-policy" in args,mode=="elastic")

    def test_low_concurrency_catalog_is_opt_in(self):
        import v3_reads
        import v3_route
        for name,expected in (("v3-elastic",[]),("v3-elastic-catalog",["catalog_items"])):
            path=str(EXAMPLES/(name+".json"))
            for action in ("plan","install","preview","evolve"):
                with self.subTest(name=name,action=action):
                    args=profiles.expand([action,"--profile",path])
                    policy=json.loads(args[args.index("--read-policy")+1])
                    self.assertEqual(policy,v3_reads.policy(dict(eventualTables=expected)))
                    readers=[args[i+1] for i,arg in enumerate(args) if arg=="--reader-node"]
                    record=dict(identity=dict(readers=readers,readPolicy=policy))
                    v3_route.pin_proxy(record)
                    if expected:
                        self.assertEqual(readers,["read-a"])
                        self.assertEqual(v3_route.socket_limit(record,1),8)
                    else:
                        self.assertNotIn("readerSockets",record)

    def test_five_reader_catalog_requires_sustained_demand(self):
        import v3_reads
        path=str(EXAMPLES/"v3-elastic-catalog-five.json")
        for action in ("plan","install","preview","evolve"):
            args=profiles.expand([action,"--profile",path])
            self.assertEqual(args.count("--reader-node"),5)
            self.assertEqual(args.count("--replica-node"),2)
            policy=json.loads(args[args.index("--read-policy")+1])
            self.assertEqual(policy,v3_reads.policy(dict(eventualTables=["catalog_items"],upRps=500)))
        self.assertEqual(v3_reads.policy()["upRps"],100)
        for count,threshold in enumerate((500,500,1000,1500,2000)):
            with self.subTest(readers=count):
                state=dict(members=[dict(phase="active") for _ in range(count)])
                requests=0
                decisions=[]
                for i,rps in enumerate((0,threshold,threshold-1,threshold,threshold)):
                    requests+=rps*2
                    sample=dict(requests=requests,active=1,epoch="p5")
                    decisions.append(v3_reads.demand(state,sample,policy,i*2))
                self.assertEqual(decisions,[0,0,0,0,1])

    def test_p5_three_reader_profile_matches_owned_lab(self):
        import v3_compare
        import v3_reads
        import v3_route
        path=str(EXAMPLES/"v3-elastic-p5.json")
        catalogs=[prefix+"products" for prefix in v3_compare.tables(True)]
        for action in ("plan","install","preview","evolve"):
            with self.subTest(action=action):
                args=profiles.expand([action,"--profile",path])
                self.assertEqual(args[args.index("--name")+1],"shop")
                self.assertEqual(args[args.index("--namespace")+1],"lab")
                readers=[args[i+1] for i,arg in enumerate(args) if arg=="--reader-node"]
                self.assertEqual(readers,["read-a","read-b","read-c"])
                self.assertEqual(args.count("--replica-node"),2)
                policy=json.loads(args[args.index("--read-policy")+1])
                self.assertEqual(policy,v3_reads.policy(dict(eventualTables=catalogs)))
                record=dict(identity=dict(readers=readers,readPolicy=policy))
                v3_route.pin_proxy(record)
                self.assertEqual(v3_route.socket_limit(record,3),3)
                self.assertEqual(v3_route.queued_socket_limit(record,3),2)

    def test_no_overrides(self):
        plain = ["plan","--name","shop"]
        self.assertEqual(profiles.expand(plain),plain)
        path = str(EXAMPLES/"v3-single.json")
        for extra in [["--name","bad"],["--single"],["--state","/a","--state=/b"],["--profile",path],
                      ["--kubeconfig","--profile=/bad"],["--state"],["--allow-signup"]]:
            with self.assertRaises(ValueError):
                profiles.expand(["plan","--profile="+path,*extra])
        with self.assertRaises(ValueError):
            profiles.expand(["plan","--profile","relative"])

    def test_strict(self):
        base = json.loads((EXAMPLES/"v3-elastic.json").read_text())
        for change in [dict(version=True),dict(version=1.0),dict(allowSignup=1),dict(manualLinking=True),
                       dict(kubeconfig="/fake"),dict(password="secret"),dict(projectOrigin="https://user:pass@app"),
                       dict(s3Files="relative"),dict(databaseNode="--single"),dict(mode="single"),
                       dict(readerNodes=[]),dict(readerNodes=["app-a"]),dict(replicaNodes=["a","a"]),
                       dict(readPolicy=None),dict(readPolicy={"upRps":1}),dict(readPolicy={"wrong":2})]:
            with self.subTest(change=change),self.assertRaises(ValueError):
                profiles._flags(dict(base,**change))
        flags = profiles._flags(dict(base,manualLinking=True,socialSiteOrigin="https://example.com",allowSignup=False))
        self.assertIn("--manual-linking",flags)
        self.assertNotIn("--allow-signup",flags)

    def test_duplicate_or_malformed(self):
        with tempfile.TemporaryDirectory() as folder:
            path = Path(folder)/"profile.json"
            for raw in ('{"name":"x","name":"y"}','{"readPolicy":{"upRps":2,"upRps":3}}','[', ' '*65537):
                path.write_text(raw)
                with self.assertRaises(ValueError):
                    profiles._read(str(path))
