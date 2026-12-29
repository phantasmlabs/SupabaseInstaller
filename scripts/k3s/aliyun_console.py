"""Local, approval-bound bridge between Manager and the Aliyun installer."""
import argparse
import fcntl
import ipaddress
import json
import os
from pathlib import Path
import socket
import socketserver
import stat
import subprocess
import sys
import threading
import time
import base64
import secrets
from contextlib import contextmanager

sys.path.insert(0, str(Path(__file__).resolve().parent))
import aliyun_auto as auto
import aliyun_inventory as inventory
import ecs
from ecs import require, matches


NAME = r"[a-z][a-z0-9-]{0,18}[a-z0-9]"
FIELDS = ("name", "region", "zone", "mode", "origin", "instanceType", "diskGiB", "maxWorkers",
          "budgetCents", "fixedCents", "peakCents", "hourlyCents", "nodes", "expires")
REQUESTS = {"status": set(), "connect": {"region"}, "disconnect": set(), "inspect": {"name"},
            "restart": {"name", "approval"}, "apply": {"name", "approval"},
            "plan": set(FIELDS[:9]) | {"existing"}}


def read(path):
    return json.loads(path.read_bytes())


def private(path):
    path.mkdir(mode=0o700, parents=True, exist_ok=True)
    info = path.lstat()
    require(path.is_absolute() and path.resolve() == path and stat.S_ISDIR(info.st_mode)
            and info.st_uid == os.geteuid() and stat.S_IMODE(info.st_mode) == 0o700,
            "private directory required")
    return path


def hosts(client, inventory_only=False, *, all_states=False):
    result, seen = [], set()
    region = client.cfg["region"]
    for page in range(1, 21):
        data = client._call("DescribeInstances", PageNumber=page, PageSize=100, **({} if all_states else {"Status":"Running"}))
        rows = data["Instances"]["Instance"]
        require(isinstance(rows, list) and len(rows) <= 100 and data.get("PageNumber", page) == page,
                "invalid inventory")
        for row in rows:
            ident = ecs._instance_id(row["InstanceId"])
            require(ident not in seen and row["RegionId"] == region, "ambiguous inventory")
            seen.add(ident)
            if inventory_only:
                ips = row.get("VpcAttributes", {}).get("PrivateIpAddress", {}).get("IpAddress", [])
                result.append(dict(id=ident, name=(row.get("InstanceName") or ident)[:128],
                                   zone=row["ZoneId"], ip=ips[0] if ips else "", status=row.get("Status","Unknown")))
                continue
            if (row.get("Status") != "Running" or row.get("OSType") != "linux"
                    or row.get("InstanceNetworkType") != "vpc"
                    or len(row.get("SecurityGroupIds", {}).get("SecurityGroupId", [])) != 1
                    or any(t.get("TagKey") in ("sbi-managed-by", "sbi-node")
                           for t in row.get("Tags", {}).get("Tag", []))):
                continue
            ips = row["VpcAttributes"]["PrivateIpAddress"]["IpAddress"]
            if len(ips) != 1 or not any(ipaddress.IPv4Address(ips[0]) in net for net in ecs._PRIVATE):
                continue
            result.append(dict(id=ident, name=(row.get("InstanceName") or ident)[:128],
                               zone=row["ZoneId"], ip=ips[0]))
        if len(seen) == data["TotalCount"]:
            return result
        require(rows, "incomplete inventory")
    raise ValueError("inventory too large")


def validate(req):
    require(isinstance(req, dict), "invalid request")
    action = req.get("action")
    require(isinstance(action, str) and action in REQUESTS, "unknown action")
    keys = set(req) - {"action"}
    require(keys <= REQUESTS[action] and REQUESTS[action] - {"existing", "zone"} <= keys, "invalid fields")
    if "name" in keys:
        require(matches(req["name"], NAME), "invalid name")
    if "region" in keys:
        require(matches(req["region"], ecs._FIELDS["region"]), "invalid region")
    if "approval" in keys:
        require(matches(req["approval"], "[0-9a-f]{64}"), "invalid approval")
    if action == "plan":
        require(req["mode"] in auto.COUNT and matches(req["instanceType"], ecs._FIELDS["instanceType"])
                and matches(req["origin"], r"https://[A-Za-z0-9.-]{1,253}"), "invalid configuration")
        for field, low, high in (("budgetCents",0,10**9), ("diskGiB",20,500), ("maxWorkers",0,99)):
            require(type(req[field]) is int and low <= req[field] <= high, "invalid limits")
        if req.get("existing"):
            ecs._instance_id(req["existing"])
        if req.get("zone"):
            require(matches(req["zone"], ecs._FIELDS["zone"]) and req["zone"].startswith(req["region"]+"-"),
                    "invalid zone")
    return action


class Console:
    def __init__(self, root, bundle, digest, profile, run=ecs._cli, role=None, ledgers=(), inventory_region=None):
        self.root, self.bundle, self.digest = private(root), bundle, digest
        self.inventory_region = inventory_region
        if inventory_region is not None:
            require(matches(inventory_region, ecs._FIELDS["region"]) and not ledgers and not bundle and not digest,
                    "inventory requires a pinned region without installation inputs")
            provider = run
            def run(argv):
                require(tuple(argv[1:3]) in {("sts","GetCallerIdentity"), ("ecs","DescribeInstances")},
                        "read-only inventory")
                return provider(argv)
        else:
            require(bundle and matches(digest, "[0-9a-f]{64}"), "invalid bundle")
        require(matches(profile, ecs._FIELDS["profile"]), "invalid profile")
        require(role is None or matches(role, "[a-zA-Z0-9-]{1,64}"), "invalid role")
        self.profile, self.run, self.role = profile, run, role
        self.ledgers = {}
        for path in ledgers:
            require((path/"done.json").is_file(), "only completed CLI deployments can be registered")
            p = read(private(path)/"plan.json")
            key = (p["accountId"], p["region"], p["name"])
            require(matches(p["name"], NAME) and p["profile"] == profile and key not in self.ledgers
                    and path != root and root not in path.parents, "ambiguous CLI ledger")
            self.ledgers[key] = path
        self.lock = threading.RLock()
        self.connection = root / "connection.json"
        self.job = root / "job.json"
        self.thread = None
        if self.job.exists() and read(self.job).get("busy"):
            auto.save(self.job, dict(busy=False, error="Operation interrupted. Check the recorded plan before resuming."))

    def identity(self, region):
        if self.role:
            subprocess.run(["aliyun", "configure", "set", "--profile", self.profile, "--mode", "EcsRamRole",
                            "--ram-role-name", self.role, "--region", region], check=True,
                           capture_output=True, timeout=30, stdin=subprocess.DEVNULL)
        client = inventory._Inventory(self.profile, region, "ecs.g7.xlarge", 100, self.run)
        return client, client.account()

    def binding(self):
        data = read(self.connection) if self.connection.exists() else {}
        if data.get("inventoryRegion") != self.inventory_region:
            return {}
        if data.get("profile") == self.profile and data.get("role") == self.role:
            return data
        return {}

    def directory(self, conn):
        account = conn["accountId"]
        require(matches(account, r"[0-9]{6,32}") and matches(conn["region"], ecs._FIELDS["region"]), "invalid account")
        return private(self.root / (account+"-"+conn["region"]))

    def projects(self, conn):
        paths = {path.name:path for path in self.directory(conn).iterdir()
                 if matches(path.name, NAME) and not path.is_symlink() and (path/"plan.json").is_file()}
        for (account, region, name), path in self.ledgers.items():
            if (account, region) == (conn["accountId"], conn["region"]):
                require(name not in paths, "duplicate CLI project")
                paths[name] = path
        return paths

    def approval(self, plan):
        return auto.digest([plan, self.digest])

    def project(self, root, conn, name):
        p = read(root/"plan.json")
        require(name == p["name"] and p["region"] == conn["region"]
                and p["accountId"] == conn["accountId"] and p["profile"] == self.profile, "wrong plan")
        summary = {key:p[key] for key in FIELDS}
        stage = "planned"
        for key in ("base", "workers", "done"):
            if (root/(key+".json")).exists():
                stage = "installed" if key == "done" else key
        summary.update(stage=stage, approval=self.approval(p))
        if p["instanceId"]:
            summary["existing"] = p["instanceId"]
        if (root/"health.json").exists() and stage == "installed":
            summary["health"] = read(root/"health.json")
        return summary

    def status(self):
        conn = self.binding()
        result = dict(connected=bool(conn), projects=[], hosts=[], busy=False)
        if self.inventory_region:
            result.update(inventoryOnly=True, region=self.inventory_region)
        if conn:
            result.update({k:conn[k] for k in ("region","accountId","hosts")})
            result["inventoryError"]=conn.get("inventoryError",False)
            if "inventory" in conn:
                result.update(inventory=conn["inventory"],inventoryAt=conn["inventoryAt"],
                              inventoryError=conn.get("inventoryError",False))
            for name, path in ([] if self.inventory_region else sorted(self.projects(conn).items())):
                result["projects"].append(self.project(path, conn, name))
            used = {p.get("existing") for p in result["projects"] if p["stage"] != "planned"}
            result["hosts"] = [row for row in result["hosts"] if row["id"] not in used]
        if self.job.exists():
            result.update(read(self.job))
        return result

    def execute(self, req):
        action = req["action"]
        if action == "disconnect":
            auto.save(self.connection, {})
            return
        if action == "connect":
            region = req["region"]
            client, account = self.identity(region)
            data = dict(region=region, accountId=account, hosts=hosts(client, bool(self.inventory_region)), inventoryRegion=self.inventory_region, profile=self.profile, role=self.role)
            require(client.account() == account, "account changed")
            auto.save(self.connection, data)
            return
        conn = self.binding()
        require(conn and self.identity(conn["region"])[1] == conn["accountId"], "account changed")
        root = private(self.projects(conn).get(req["name"], self.directory(conn)/req["name"]))
        if action == "plan":
            require(req["region"] == conn["region"], "region mismatch")
            existing = req.get("existing") or None
            require(not existing or not any(
                p.get("existing") == existing and p["name"] != req["name"]
                for p in self.status()["projects"] if p["stage"] != "planned"), "host already in use")
            require(not existing or any(h["id"] == existing for h in conn["hosts"]), "unknown host")
            args = argparse.Namespace(action="plan", state=root, expected_account=conn["accountId"], region=conn["region"], profile=self.profile,
                    name=req["name"], existing=existing, zone=req.get("zone") or None, mode=req["mode"],
                    instance_type=req["instanceType"], origin=req["origin"], disk=req["diskGiB"],
                    max_workers=req["maxWorkers"], budget=req["budgetCents"])
            auto.execute(args, self.run)
            return
        project = self.project(root, conn, req["name"])
        if action in ("apply", "restart"):
            require(project["approval"] == req["approval"], "stale approval")
        if action == "apply":
            require(project["stage"] != "installed", "already installed")
            p = read(root/"plan.json")
            require(self.approval(p) == req["approval"], "stale approval")
            auto.execute(argparse.Namespace(action="apply", state=root, approve=auto.digest(p),
                         digest=self.digest, bundle=self.bundle), self.run)
            # The installation receipt is authoritative even if the first health probe times out.
            import aliyun_ops
            try:
                auto.save(root/"health.json", aliyun_ops.operate(root, "inspect", self.run))
            except Exception:
                raise ValueError("initial inspection failed") from None
            return
        require(project["stage"] == "installed", "not installed")
        import aliyun_ops
        auto.save(root/"health.json", aliyun_ops.operate(root, action, self.run))

    def work(self, req):
        job = dict(busy=False, action=req["action"], target=req.get("name",""))
        try:
            self.execute(req)
        except Exception as exc:
            # Never transmit cloud responses, subprocess errors, request bodies or credentials.
            job["error"] = public_error(req["action"], exc)
        with self.lock:
            auto.save(self.job, job)

    def handle(self, req):
        with self.lock:
            action = validate(req)
            state = self.status()
            if action == "status":
                return state
            if self.inventory_region and (action not in ("connect","disconnect") or
                                          req.get("region", self.inventory_region) != self.inventory_region):
                return dict(blocked=True,error="Read-only regional inventory.")
            if state["busy"] or (not state["connected"] and action not in ("connect","disconnect")):
                return dict(blocked=True, error="Busy or disconnected. Refresh and retry.")
            if action in ("apply", "restart", "inspect"):
                project = next((p for p in state["projects"] if p["name"] == req["name"]), None)
                if (not project or (action != "inspect" and project["approval"] != req["approval"])
                        or (action == "apply") == (project["stage"] == "installed")):
                    return dict(blocked=True, error="Stale plan or incompatible project state.")
            auto.save(self.job, dict(busy=True, action=action, target=req.get("name","")))
            self.thread = threading.Thread(target=self.work, args=(req,))
            self.thread.start()
            return self.status()



class RegionalConsole(Console):
    """Enable a separate deployment role only after a successful connection probe.

    Never run mutating commands with the instance profile, including when a
    role session expires. The budget/intent gate in Console remains mandatory.
    """
    SOURCE = "sbi-inventory"
    DEPLOY = "sbi-deploy"
    SESSION = "sbi-installer"

    PREVIEW = {("sts", "GetCallerIdentity"), ("ros", "ValidateTemplate"),
               *(("ecs", op) for op in ("DescribeInstances", "DescribeImages", "DescribePrice",
                                         "DescribeAvailableResource", "DescribeInstanceRamRole"))}

    def __init__(self, root, region, role, arn="", bundle=None, digest="", run=ecs._cli,
                 *, project="", target="", controller=""):
        require(role and matches(region, ecs._FIELDS["region"]), "invalid regional identity")
        super().__init__(root, None, None, self.DEPLOY, run, role=role, inventory_region=region)
        self.region, self.arn = region, arn
        if project or target:
            require(matches(project, NAME) and ecs._instance_id(controller)
                    and (target == "new" or ecs._instance_id(target)) and target != controller,
                    "pin a project and a non-controller deployment target")
        self.project_name, self.target = project, target
        self.controller = ecs._instance_id(controller) if controller else ""
        self.operation = None
        self.bundle, self.digest = bundle, digest
        self.provider = run
        self.run = self.deployment_call
        self.delegated = False
        self.single = None

    def approval(self, plan):
        return auto.digest([plan, self.digest, self.role, self.arn,
                            self.project_name, self.target, self.controller] +
                           ([self.single.cfg] if self.single else []))

    def status(self):
        state = super().status()
        if self.single:
            state["singleOnly"] = True
        if not self.project_name and self.inventory_region is None:
            state["planOnly"] = True
        if self.controller:
            state["hosts"] = [h for h in state["hosts"] if h["id"] != self.controller]
        return state

    def authorized(self, req):
        if req["action"] in ("status", "connect", "disconnect"):
            return True
        if req["action"] == "plan":
            if self.single:
                return req["name"] == self.project_name and not req.get("existing")
            if self.controller and req.get("existing") == self.controller:
                return False
            return not self.project_name or (req["name"] == self.project_name
                                              and (req.get("existing") or "new") == self.target)
        if not self.project_name or req["name"] != self.project_name:
            return False
        conn = self.binding()
        path = self.projects(conn).get(self.project_name) if conn else None
        return bool(path and (read(path/"plan.json")["instanceId"] or "new") == self.target)


    def deployment_call(self, argv):
        require(argv[:1] == ["aliyun"] and argv[3:7] == ["--profile", self.DEPLOY, "--region", self.region],
                "deployment identity mismatch")
        require(self.delegated or tuple(argv[1:3]) == ("sts", "GetCallerIdentity"),
                "deployment session unavailable")
        if self.single:
            import ess
            if tuple(argv[1:3]) in self.PREVIEW:
                return self.provider(argv)
            require(argv[1] == "ess", "ESS only")
            if argv[2] not in ess.Inventory._actions:
                require(self.operation == "apply" and argv[2] in ("ExecuteScalingRule", "DetachInstances"),
                        "unapproved ESS action")
                group = self.single.cfg["ess"]
                if argv[2] == "ExecuteScalingRule":
                    require(argv[argv.index("--ScalingRuleAri")+1] == group["ruleAri"], "wrong rule")
                else:
                    require(argv[argv.index("--ScalingGroupId")+1] == group["groupId"] and
                            argv[argv.index("--InstanceIds.1")+1] != self.controller, "protected host")
            return self.provider(argv)
        require(tuple(argv[1:3]) in self.PREVIEW or
                (self.project_name and self.operation in ("apply", "restart", "inspect")),
                "preview only")
        return self.provider(argv)

    def source(self):
        self.configure(self.SOURCE, "EcsRamRole", "--ram-role-name", self.role)
        def readonly(argv):
            require(tuple(argv[1:3]) in {("sts","GetCallerIdentity"), ("ecs","DescribeInstances")}
                    and argv[3:7] == ["--profile", self.SOURCE, "--region", self.region], "read-only inventory")
            return self.provider(argv)
        return inventory._Inventory(self.SOURCE, self.region, "ecs.g7.xlarge", 100, readonly)

    def configure(self, profile, mode, *args):
        subprocess.run(["aliyun", "configure", "set", "--profile", profile, "--mode", mode,
                        "--region", self.region, *args], check=True, capture_output=True,
                       timeout=30, stdin=subprocess.DEVNULL)

    def identity(self, region):
        require(region == self.region, "region mismatch")
        self.delegated = False
        account = self.source().account()
        prefix = "acs:ram::"+account+":role/"
        target = self.arn.removeprefix(prefix)
        require(self.arn.startswith(prefix) and matches(target, "[a-zA-Z0-9-]{1,64}")
                and target.lower() != self.role.lower(), "invalid deployment role")
        self.configure(self.DEPLOY, "ChainableRamRoleArn", "--source-profile", self.SOURCE,
                       "--ram-role-arn", self.arn, "--role-session-name", self.SESSION)
        identity = auto.api(dict(profile=self.DEPLOY, region=region), self.run, "sts", "GetCallerIdentity")
        expected = f"acs:ram::{account}:assumed-role/{target}/{self.SESSION}"
        require(identity.get("AccountId") == account and str(identity.get("Arn")).lower()==expected.lower(),
                "account changed")
        self.delegated = True
        return inventory._Inventory(self.DEPLOY, region, "ecs.g7.xlarge", 100, self.run), account

    def prerequisites(self):
        if self.single:
            return self.single.check()
        import shutil
        require(all(shutil.which(name) for name in ("ssh-keygen","openssl")), "missing release tools")
        try:
            import aliyun_boot
            aliyun_boot.release_digest()
            if not self.project_name:
                return
            require(self.bundle and self.bundle.is_absolute() and matches(self.digest,"[0-9a-f]{64}"),
                    "missing release")
            aliyun_boot.verify_payload(self.bundle, self.digest)
        except Exception as exc:
            if isinstance(exc, ValueError) and "oss2" in str(exc):
                raise
            raise ValueError("missing verified payload") from None

    def binding(self):
        data = super().binding()
        if data.get("region") != self.region or (
                self.inventory_region is None and data.get("authority") != self.arn):
            return {}
        return data

    def fallback(self, data):
        with self.lock:
            self.delegated = False
            self.inventory_region = self.region
            auto.save(self.connection, data)

    def refresh_inventory(self, conn, previous):
        # Use only the source identity. Keep the last snapshot on provider
        # errors and never use display-only rows as deployment candidates.
        try:
            client = self.source()
            require(client.account() == conn["accountId"], "account changed")
            rows = hosts(client,True,all_states=True)
            require(client.account() == conn["accountId"], "account changed")
            conn.update(inventory=rows,inventoryAt=int(time.time()),inventoryError=False)
        except Exception:
            conn["inventoryError"] = True
        with self.lock:
            auto.save(self.connection,conn)
            auto.save(self.job,previous)

    def connect(self):
        self.fallback({})
        source = self.source()
        account = source.account()
        rows = hosts(source,True,all_states=True)
        data = dict(region=self.region, accountId=account, hosts=[h for h in rows if h["status"]=="Running"],
                    profile=self.profile, role=self.role, inventoryRegion=self.region)
        require(source.account()==account, "account changed")
        data.update(inventory=rows,inventoryAt=int(time.time()))
        require(source.account()==account, "account changed")
        self.fallback(data)
        if not self.arn:
            raise ValueError("missing deployment role")
        try:
            client, effective = self.identity(self.region)
            require(account == effective, "account changed")
            eligible = hosts(client, inventory_only=not self.project_name or bool(self.single))
        except Exception:
            self.fallback(data)
            raise ValueError("delegation unavailable") from None
        try:
            # Validate syntax and ROS access without creating or quoting a resource.
            probe = dict(ROSTemplateFormatVersion="2015-09-01",
                         Resources=dict(Vpc=dict(Type="ALIYUN::ECS::VPC",Properties=dict(CidrBlock="10.80.0.0/16"))))
            auto.api(dict(profile=self.profile,region=self.region), self.run, "ros",
                     "ValidateTemplate", TemplateBody=auto.encode(probe))
        except Exception:
            self.fallback(data)
            raise ValueError("ROS preflight denied") from None
        self.prerequisites()
        with self.lock:
            auto.save(self.connection, dict(data, inventoryRegion=None, hosts=eligible, authority=self.arn))
            self.inventory_region = None

    def execute(self, req):
        try:
            if req["action"] == "connect":
                require(req["region"] == self.region, "region mismatch")
                self.connect()
            elif req["action"] == "disconnect":
                self.fallback({})
            else:
                require(self.inventory_region is None, "read-only inventory")
                require(self.authorized(req), "project not enabled")
                self.operation = req["action"]
                if self.single:
                    self.single.execute(req)
                else:
                    super().execute(req)
        except Exception:
            if self.inventory_region is None and not self.delegated:
                self.fallback({})
                raise ValueError("delegation unavailable") from None
            raise
        finally:
            self.operation = None
            self.delegated = False

    def handle(self, req):
        validate(req)
        if req.get("region", self.region) != self.region:
            return dict(blocked=True,error="Region pinned by installer.")
        with self.lock:
            if not self.authorized(req):
                return dict(blocked=True, error="ROS writes require an enabled project and pinned target.")
            return super().handle(req)


def public_error(action, exc):
    from aliyun_host import DeploymentFailure, FAILURES
    if isinstance(exc, DeploymentFailure):
        return FAILURES[exc.code]
    for fragment, message in (
        ("wrong ESS project configuration", "Use the configured single-server specification with zero workers."),
        ("project group occupied", "The launch group is occupied. No new server was requested."),
        ("uncertain ESS submission", "Check the recorded ESS activity. Automatic resubmission is disabled."),
        ("missing deployment role", "Read-only. Configure a separate deployment RAM role and refresh the connection."),
        ("delegation unavailable", "Read-only. Check sts:AssumeRole, deployment role trust, ECS inventory permissions and Alibaba Cloud CLI 3.3+."),
        ("ROS preflight denied", "Read-only. The deployment role could not validate a ROS template. Check ROS endpoint and template compatibility."),
        ("missing verified payload", "Read-only. Verify the pinned amd64 offline bundle, V3 images and Installer release."),
        ("missing release tools", "Read-only. Install OpenSSL and ssh-keygen on the Installer host."),
        ("initial inspection failed", "Installed. Initial health check failed. Retry Check health."),
        ("account changed", "Account changed. Reconnect RAM."),
        ("existing instance role", "Existing RAM role protected. Choose another host or disable workers."),
        ("expired", "Plan expired. Refresh inventory and create another plan."),
        ("budget", "Estimated cost exceeds the approved budget."),
        ("host", "Host check failed. Check Cloud Assistant, network and existing services."),
        ("deployment started", "Deployment already started. Resume its existing plan."),
        ("no available zone", "Instance type or disk unavailable. Try another specification."),
        ("oss2", "Install OSS SDK with AuthV4 on the management host."),
        ("storage key issuance", "Storage key state uncertain. Check RAM before retrying."),
        ("price changed", "Inventory or quote changed. Review a new plan."),
    ):
        if isinstance(exc, ValueError) and fragment in str(exc):
            return message
    return {"connect":"RAM connection failed. Check the CLI identity and ECS read permissions.",
            "plan":"Plan failed. Check inventory, ROS access and project settings.",
            "apply":"Deployment incomplete. Check ROS events and the recorded stage before retrying.",
            "restart":"Restart not confirmed. Inspect service health before retrying.",
            "inspect":"Inspection failed. Check the role and Cloud Assistant."}.get(action,"Operation failed.")


def manager_request(console, req):
    # Reject historical cloud purchase approvals as well as new purchase plans.
    with console.lock:
        action = validate(req)
        if action=="status" and isinstance(console,RegionalConsole):
            state = console.status()
            if state["connected"] and not state["busy"] and time.monotonic() >= getattr(console,"next_inventory",0):
                console.next_inventory = time.monotonic()+30
                previous = read(console.job) if console.job.exists() else {"busy":False}
                auto.save(console.job,dict(busy=True,action="inventory",target=""))
                console.thread = threading.Thread(target=console.refresh_inventory,args=(console.binding(),previous))
                console.thread.start()
                return console.status()
            return state
        if action in ("plan", "apply"):
            plan = req if action == "plan" else next(
                (p for p in console.status()["projects"] if p["name"] == req["name"]), {})
            if not plan.get("existing") or plan.get("mode") != "single" or plan.get("maxWorkers") != 0:
                return dict(blocked=True,error="Only existing servers can be attached.")
        return console.handle(req)


class Handler(socketserver.StreamRequestHandler):
    timeout = 5

    def handle(self):
        try:
            line = self.rfile.readline(8193)
            require(len(line) <= 8192 and line.endswith(b"\n"), "invalid frame")
            response = manager_request(self.server.console, json.loads(line))
        except Exception:
            response = dict(blocked=True, error="Invalid request or unavailable state.")
        self.wfile.write(auto.encode(response).encode()+b"\n")


@contextmanager
def local_manager(args):
    if not args.manager:
        yield None
        return
    require(1024 <= args.port <= 65535, "invalid local port")
    home = private(args.state/"manager")
    keys = home/"keys.json"
    if not keys.exists():
        require(not (home/"manager.db").exists(), "restore original Manager key")
        auto.save(keys, dict(MASTER_ENCRYPTION_KEY=base64.b64encode(secrets.token_bytes(32)).decode(),
                             PROVISIONER_TOKEN=secrets.token_hex(32)))
    addr = "127.0.0.1:" + str(args.port)
    env = dict(read(keys), HOME=str(home), PATH=os.defpath, ALIYUN_SOCKET=str(args.socket),
               MANAGER_LISTEN_ADDR=addr, PUBLIC_ORIGIN="http://"+addr,
               MANAGER_DATABASE_PATH=str(home/"manager.db"), PROVISIONER_URL="http://127.0.0.1:1",
               FUNCTION_UPLOAD_SPOOL_DIR=str(private(home/"uploads")),
               WEB_DIST_PATH=str(args.web.resolve()) if args.web else "")
    with subprocess.Popen([str(args.manager.resolve())], env=env, cwd=home) as child:
        try:
            print("Installer: http://"+addr+"/aliyun", flush=True)
            yield child
        finally:
            if child.poll() is None:
                child.terminate()


def serve(args):
    os.umask(0o077)
    root = private(args.state)
    path = args.socket
    parent = path.parent.lstat()
    require(path.is_absolute() and path.parent.resolve() == path.parent and stat.S_ISDIR(parent.st_mode)
            and parent.st_uid == os.geteuid() and not parent.st_mode & 0o022, "unsafe socket parent")
    with (root/"console.lock").open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX|fcntl.LOCK_NB)
        if args.role:
            os.environ["HOME"] = str(private(root/"identity"))
        if args.regional_bridge:
            require(not args.inventory_region and not args.ledger and not args.manager, "conflicting regional mode")
            bundle = os.environ.get("SBI_OFFLINE_DIR")
            console = RegionalConsole(root, args.regional_bridge, args.role, os.environ.get("SBI_DEPLOY_ROLE_ARN",""),
                                      Path(bundle) if bundle else None, os.environ.get("SBI_BUNDLE_DIGEST",""),
                                      project=os.environ.get("SBI_ROS_PROJECT",""),
                                      target=os.environ.get("SBI_ROS_TARGET",""),
                                      controller=os.environ.get("SBI_CONTROLLER_ID",""))
            if os.environ.get("SBI_SINGLE_ESS"):
                from aliyun_single import Project
                console.single = Project(console, read(Path(os.environ["SBI_SINGLE_ESS"])))
        else:
            console = Console(root, args.bundle, args.digest, args.profile, role=args.role, ledgers=args.ledger, inventory_region=args.inventory_region)
        if path.exists() or path.is_symlink():
            require(stat.S_ISSOCK(path.lstat().st_mode), "unexpected socket file")
            with socket.socket(socket.AF_UNIX) as probe:
                try:
                    probe.connect(str(path))
                except ConnectionRefusedError:
                    path.unlink()
                else:
                    raise ValueError("socket in use")
        with socketserver.UnixStreamServer(str(path), Handler) as server:
            server.console = console
            if args.gid is not None:
                os.chown(path, -1, args.gid)
            path.chmod(0o660 if args.gid is not None else 0o600)
            try:
                with local_manager(args) as child:
                    server.timeout = 0.5
                    while child is None or child.poll() is None:
                        server.handle_request()
                    raise SystemExit(child.returncode)
            finally:
                path.unlink(missing_ok=True)
                if console.thread:
                    console.thread.join()


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    for key in ("socket","state","bundle"):
        parser.add_argument("--"+key, required=key != "bundle", type=lambda x: Path(x).parent.resolve() / Path(x).name)
    parser.add_argument("--digest")
    parser.add_argument("--regional-bridge", help="Pin a region and probe an optional separate deployment RAM role")
    parser.add_argument("--inventory-region", help="Only allow regional account and ECS inventory queries")
    parser.add_argument("--profile", default="default")
    parser.add_argument("--role", help="Use an attached management ECS RAM role in a private CLI home")
    parser.add_argument("--gid", type=int, help="Optional Manager socket group")
    parser.add_argument("--ledger", action="append", default=[], type=lambda x: Path(x).parent.resolve() / Path(x).name,
                        help="Register a completed CLI state directory in place (repeatable)")
    parser.add_argument("--manager", type=Path, help="Start an isolated loopback-only Installer alongside this bridge")
    parser.add_argument("--web", type=Path)
    parser.add_argument("--port", type=int, default=18080)
    try:
        serve(parser.parse_args())
    except KeyboardInterrupt:
        pass
