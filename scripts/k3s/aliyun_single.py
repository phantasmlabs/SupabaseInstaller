"""Single fixed V3 server via a pre-existing, bounded ESS group and pinned SSH."""
from contextlib import contextmanager
import fcntl
import stat
import argparse
import base64
import hashlib
import json
import os
from pathlib import Path
import secrets
import time

import aliyun_auto as auto
import aliyun_boot
import aliyun_ops
import bundle
import ecs
import ess
import ssh_deploy as ssh
from ecs import require


class Launcher(ess.ESS):
    _actions = ess.Inventory._actions | {"ExecuteScalingRule", "DetachInstances"}

    def empty(self):
        g = self.check_group()
        require(g["MaxSize"] == 1 and g["TotalCapacity"] == 0 and not self.members(),
                "project group occupied")
        return self.preflight()

    def submit(self, operation):
        # Use the same final capacity/price check for the tokenized request.
        require(self.empty() == self.cfg["maxHourlyCents"], "price changed")
        result = self.api("ExecuteScalingRule", ScalingRuleAri=self.rule,
                          ClientToken=self.token(operation, "up"))
        require(ecs.matches(result.get("ScalingActivityId"), "asa-[a-z0-9]+"),
                "uncertain ESS submission")
        return result["ScalingActivityId"]

    def detach(self, job):
        ident = job["id"]
        require(self.resolve(job["activity"]) == ident and set(self.members()) == {ident},
                "ESS member changed")
        result = self.api("DetachInstances", ScalingGroupId=self.group,
                          **{"InstanceIds.1": ident}, LifecycleHook="false",
                          ClientToken=self.token(job["operation"], "detach"))
        activity = result["ScalingActivityId"]
        require(ecs.matches(activity, "asa-[a-z0-9]+"), "invalid detach receipt")
        return activity

    def detached(self, job):
        rows = self.rows("ScalingActivities", **{"ScalingActivityIds.1": job["detach"]})
        if not rows:
            return False
        row, = rows
        require(row["ScalingGroupId"] == self.group and row["ScalingActivityId"] == job["detach"],
                "wrong detach activity")
        if row["StatusCode"] in ("InProgress", "Pending", "Waiting"):
            return False
        require(row["StatusCode"] == "Successful", "detach failed")
        return job["id"] not in self.members()

    def fixed(self, job):
        ident = ecs._instance_id(job["id"])
        require(ident not in self.members(), "still managed by ESS")
        row, = ecs._rows(self._call("DescribeInstances", InstanceIds=json.dumps([ident])), "Instances", "Instance")
        require(row["InstanceId"] == ident and row["Status"] == "Running"
                and row["RegionId"] == self.cfg["region"] and row["ZoneId"] == self.cfg["zone"]
                and row["VpcAttributes"]["PrivateIpAddress"]["IpAddress"] == [job["ip"]]
                and row["SecurityGroupIds"]["SecurityGroupId"] == [self.cfg["securityGroupId"]]
                and row["VpcAttributes"]["VSwitchId"] == self.cfg["vSwitchId"]
                and not row["PublicIpAddress"]["IpAddress"] and not row.get("EipAddress",{}).get("IpAddress"),
                "detached instance changed")


def wait(check, seconds=180):
    deadline = time.monotonic() + seconds
    while time.monotonic() < deadline:
        result = check()
        if result:
            return result
        time.sleep(2)
    raise ValueError("unconfirmed ESS operation")


@contextmanager
def launch_lock(*, required=False):
    """Serialize the fixed-project and cluster launchers on the same empty group."""
    path = os.environ.get("SBI_ESS_LOCK")
    if not path and not required:
        yield
        return
    require(path and Path(path).is_absolute() and Path(path).resolve() == Path(path),
            "missing shared ESS lock")
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    try:
        info = os.fstat(fd)
        require(stat.S_ISREG(info.st_mode) and info.st_nlink == 1 and info.st_uid == 0
                and not info.st_mode & 0o022, "unsafe shared ESS lock")
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        yield
    finally:
        os.close(fd)


def reserve(root, client, plan, controller):
    with launch_lock():
        return reserve_locked(root, client, plan, controller)


def reserve_locked(root, client, plan, controller):
    path = root/"base.json"
    if not path.exists():
        require(client.empty() == plan["hourlyCents"], "price changed")
        require(time.time() < plan["expires"], "plan expired")
        auto.save(path, dict(operation=secrets.token_hex(16), plan=auto.digest(plan)))
        # Never resubmit a lost response, even after the ESS idempotency window.
        job = json.loads(path.read_text())
        client.cfg["maxHourlyCents"] = plan["hourlyCents"]
        job["activity"] = client.submit(job["operation"])
        auto.save(path, job)
    job = json.loads(path.read_text())
    require(job["plan"] == auto.digest(plan) and job.get("activity"), "uncertain ESS submission")
    if "id" not in job:
        ident = wait(lambda: client.resolve(job["activity"]))
        require(ident != controller, "protected host")
        job.update(id=ident, name=client.node_name(ident))
        def ready():
            info = client.inspect_worker(job)
            if not info or info["status"] != "Running":
                return None
            try:
                key = client.worker_key(ident, info["ip"])
            except ess.IdentityPending:
                return None
            raw = base64.b64decode(key.split()[1], validate=True)
            return dict(ip=info["ip"], fingerprint="SHA256:"+base64.b64encode(
                hashlib.sha256(raw).digest()).decode().rstrip("="))
        job.update(wait(ready))
        auto.save(path, job)
    require(job["id"] != controller, "protected host")
    if "detach" not in job:
        job["detach"] = client.detach(job)
        auto.save(path, job)
    if not job.get("detached"):
        wait(lambda: client.detached(job))
        job["detached"] = True
        auto.save(path, job)
    client.fixed(job)
    return job


class Project:
    def __init__(self, console, config):
        self.cfg = config
        self.console = console
        self.credentials = Path(os.environ["CREDENTIALS_DIRECTORY"])
        require(config["ecs"]["region"] == console.region and config["ecs"]["currency"] == "CNY"
                and config["ess"]["ruleAri"].split(":")[4] == config["account"]
                and config["controller"] == console.controller and config["name"] == console.project_name
                and console.target == "new" and console.bundle and console.digest,
                "invalid ESS project binding")

    def client(self):
        c = self.cfg
        client = Launcher(dict(c["ecs"], profile=self.console.profile), c["cluster"], c["ess"], self.console.run)
        client.identity_anchor = c["anchorIp"]
        return client

    def inputs(self):
        key = json.loads((self.credentials/"storage").read_text())
        region = self.console.region
        return ssh.storage(self.cfg["name"], dict(bucket=self.cfg["bucket"], region=region,
            endpoint="https://s3.oss-"+region+"-internal.aliyuncs.com",
            accessKeyId=key["AccessKeyId"], secretAccessKey=key["AccessKeySecret"]))

    def args(self, root):
        return argparse.Namespace(arch="amd64", state=root, bundle=self.console.bundle, digest=self.console.digest)

    def check(self):
        self.inputs()
        require((self.credentials/"login").read_text().startswith("-----BEGIN OPENSSH PRIVATE KEY-----"),
                "missing host credential")
        bundle.manifest(self.args(self.console.root))
        aliyun_boot.release_digest()

    def plan(self, root, req):
        require(not (root/"base.json").exists(), "deployment started")
        c = self.cfg["ecs"]
        require(req["mode"] == "single" and not req.get("existing") and req["maxWorkers"] == 0
                and req["instanceType"] == c["instanceType"] and req["diskGiB"] == c["systemDiskGiB"]
                and req.get("zone", c["zone"]) == c["zone"], "wrong ESS project configuration")
        price = self.client().empty()
        data = dict(req, zone=c["zone"], nodes=["data-a"], existing=None, instanceId=None,
                    profile=self.console.profile, accountId=self.cfg["account"], fixedCents=price,
                    peakCents=price, hourlyCents=price, expires=int(time.time())+1800,
                    installerSHA256=aliyun_boot.release_digest(), binding=auto.digest(self.cfg))
        auto.save(root/"plan.json", data)

    def execute(self, req):
        bridge = self.console
        conn = bridge.binding()
        require(conn and bridge.identity(bridge.region)[1] == conn["accountId"] == self.cfg["account"]
                and req["name"] == self.cfg["name"], "account changed")
        root = bridge.directory(conn)/req["name"]
        root.mkdir(mode=0o700, exist_ok=True)
        require(root.resolve() == root and root.stat().st_uid == os.geteuid()
                and not root.stat().st_mode & 0o077, "unsafe project directory")
        if req["action"] == "plan":
            return self.plan(root, req)
        plan = json.loads((root/"plan.json").read_text())
        require(plan.get("binding") == auto.digest(self.cfg) and plan["name"] == req["name"]
                and (req["action"] == "inspect" or bridge.approval(plan) == req["approval"]), "stale approval")
        client = self.client()
        key = (self.credentials/"login").read_text()
        done = root/"done.json"
        if req["action"] == "apply":
            require(not done.exists() and plan["hourlyCents"] <= plan["budgetCents"], "budget exceeded")
            require(plan["installerSHA256"] == aliyun_boot.release_digest(), "installer changed")
            inputs = self.inputs()
            args = self.args(root)
            # Fully verify the release before the only billable operation.
            ssh.package(args).unlink()
            job = reserve(root, client, plan, bridge.controller)
        else:
            require(done.exists(), "not installed")
            job = json.loads((root/"base.json").read_text())
            require(job["plan"] == auto.digest(plan) and job["id"] != bridge.controller, "wrong host")
            client.fixed(job)
        target = dict(host=job["ip"], port=22, user="root", fingerprint=job["fingerprint"])
        with ssh.connect(target, key, root) as run:
            if req["action"] == "apply":
                run('cloud-init status --wait >/dev/null\ntest "$(cat /var/lib/cloud/data/instance-id)" = '
                    + ecs._instance_id(job["id"]), timeout=240)
                cluster = ssh.install(args, run, dict(plan, hostname=ssh.preflight(run)), inputs)
                auto.save(done, dict(cluster=cluster, id=job["id"]))
            receipt = json.loads(done.read_text())
            require(receipt["id"] == job["id"], "wrong host")
            command = aliyun_ops._command(plan["name"], receipt["cluster"],
                                         "restart" if req["action"] == "restart" else "inspect")
            report = aliyun_ops._summarize(json.loads(run(command, timeout=420)), plan, 0, "disabled")
            auto.save(root/"health.json", report)
