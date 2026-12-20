"""One explicitly approved, fixed application worker on a pre-bound ESS group.

The SSH join service has its own RAM session and private journal. It never reads
storage credentials or calls the independent project's deployment handler.
"""
import os
from pathlib import Path
import secrets
import time

import aliyun_auto as auto
import aliyun_boot
from aliyun_console import RegionalConsole, private, read
import aliyun_single as single
import bundle
import ecs
from ecs import require
import ssh_deploy as ssh


def from_config(args):
    env = os.environ
    state = private(args.state / "ess-identity")
    os.environ["HOME"] = str(private(state / "identity"))
    console = RegionalConsole(state, env["SBI_REGION"], env["SBI_RAM_ROLE"],
                              env["SBI_DEPLOY_ROLE_ARN"], args.bundle, args.digest,
                              project=env["SBI_ROS_PROJECT"], target=env["SBI_ROS_TARGET"],
                              controller=env["SBI_CONTROLLER_ID"])
    project = single.Project(console, read(Path(env["SBI_SINGLE_ESS"])))
    console.single = project
    require(project.cfg["anchorIp"] == args.server and env.get("SBI_ESS_LOCK"),
            "ESS anchor or shared lock missing")
    return project


def _identity(project, binding):
    require(binding.get("project") and binding.get("cluster") and binding.get("namespace")
            and binding["project"] == os.environ.get("SBI_ESS_JOIN_PROJECT")
            and binding["cluster"] == os.environ.get("SBI_ESS_JOIN_CLUSTER"),
            "ESS not authorized for this project and cluster")
    console = project.console
    require(console.identity(console.region)[1] == project.cfg["account"], "ESS account changed")
    key = (project.credentials/"login").read_text()
    require(key.startswith("-----BEGIN OPENSSH PRIVATE KEY-----") and 64 < len(key) < 32768,
            "missing worker SSH credential")
    return key


def _identity_digest(project, binding):
    c = project.console
    return auto.digest([binding, project.cfg, c.digest, c.role, c.arn, aliyun_boot.release_digest(),
                        bundle.transfer(Path(__file__)), bundle.transfer(Path(__file__).with_name("cluster_join.py"))])


def preview(project, root, binding):
    """Read-only quote. A new preview invalidates any earlier unspent approval."""
    with single.launch_lock(required=True):
        private(root)
        require(not (root/"pending.json").exists(), "reconcile pending worker first")
        console = project.console
        try:
            _identity(project, binding)
            bundle.manifest(project.args(root))
            price = project.client().empty()
            require(type(price) is int and price > 0, "missing price")
            spec = project.cfg["ecs"]
            summary = dict(region=console.region, zone=spec["zone"], instanceType=spec["instanceType"],
                           diskGiB=spec["systemDiskGiB"], hourlyCents=price, expires=int(time.time())+900)
            plan = dict(summary, binding=_identity_digest(project, binding), nonce=secrets.token_hex(16))
            auto.save(root/"quote.json", plan)
            return dict(summary, approval=auto.digest(plan))
        finally:
            console.delegated = False


def apply(project, root, binding, approval, join):
    """One reservation per quote. An uncertain submission blocks future purchases."""
    console = project.console
    with single.launch_lock(required=True):
        private(root)
        plan = read(root/"quote.json")
        require(auto.digest(plan) == approval and plan["binding"] == _identity_digest(project, binding),
                "stale worker approval")
        request = private(root/approval)
        pending = root/"pending.json"
        if (request/"done.json").exists():
            return read(request/"done.json")
        require(time.time() < plan["expires"], "worker approval expired")
        require(not pending.exists(), "reconcile pending worker first")
        try:
            key = _identity(project, binding)
            ssh.package(project.args(request)).unlink()
            client = project.client()
            require(client.empty() == plan["hourlyCents"] and time.time() < plan["expires"],
                    "worker quote changed or expired")
            auto.save(pending, dict(approval=approval))
            console.operation = "apply"
            try:
                job = single.reserve_locked(request, client, plan, console.controller)
            except Exception:
                # reserve_locked durably creates base.json before the API call.
                if not (request/"base.json").exists():
                    pending.unlink()
                raise
        finally:
            console.delegated = False
            console.operation = None
    target = dict(host=job["ip"], port=22, user="root", fingerprint=job["fingerprint"])
    with ssh.connect(target, key, request) as run:
        run('cloud-init status --wait >/dev/null\ntest "$(cat /var/lib/cloud/data/instance-id)" = '
            + ecs._instance_id(job["id"]), timeout=240)
    result = join(job, key)
    require(result["ip"] == job["ip"] and result["uid"] and result["name"], "unexpected joined node")
    auto.save(request/"done.json", result)
    pending.unlink()
    return result
