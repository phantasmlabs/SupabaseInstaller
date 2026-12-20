"""Opt-in, approval-bound Aliyun V3 installer. CLI credentials stay on the operator host."""
import argparse
import fcntl
import hashlib
import json
import os
from pathlib import Path
import stat
import subprocess
import sys
import tempfile
import time
import uuid

sys.path.insert(0, str(Path(__file__).resolve().parent))
import aliyun_inventory as inventory
import aliyun_stack
import aliyun_ess_stack
import ecs
from ecs import matches, require

HOSTS = ("data-a", "data-b", "data-c", "app-a", "read-a")
COUNT = dict(single=1, ha=4, elastic=5)


def encode(obj):
    return json.dumps(obj, sort_keys=True, separators=(",", ":"))


def digest(obj):
    return hashlib.sha256(encode(obj).encode()).hexdigest()


def save(path, obj):
    with tempfile.NamedTemporaryFile(dir=path.parent, delete=False, mode="w") as tmp:
        tmp.write(encode(obj))
        tmp.flush()
        os.fsync(tmp.fileno())
    os.replace(tmp.name, path)
    fd = os.open(path.parent, os.O_RDONLY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def public_key(root):
    key = root / "nodes"
    if not key.exists():
        subprocess.run(["ssh-keygen", "-q", "-t", "rsa", "-b", "3072", "-N", "", "-C", "sbi",
                        "-f", str(key)], check=True, stdin=subprocess.DEVNULL)
    require(stat.S_ISREG(key.lstat().st_mode) and not key.stat().st_mode & 0o077,
            "unsafe node key")
    return " ".join(subprocess.check_output(["ssh-keygen", "-y", "-f", str(key)],
                                           stdin=subprocess.DEVNULL, text=True).split()[:2])


def discover(p, run):
    if p["instanceId"] and p["mode"] == "single" and p["maxWorkers"] == 0:
        # No purchase or worker configuration: availability of a different SKU is irrelevant.
        client = inventory._Inventory(p["profile"], p["region"], p["instanceType"], p["diskGiB"], run)
        zone, existing = client.anchor(p["instanceId"])
        require(matches(zone, ecs._FIELDS["zone"]) and zone.startswith(p["region"]+"-")
                and p["zone"] in (None, zone), "existing ECS zone mismatch")
        return dict(accountId=client.account(), zone=zone, imageId=None, hourlyCents=0, existing=existing)
    return inventory.discover(p["profile"], p["region"], p["instanceType"], p["diskGiB"],
                              p["instanceId"], p["zone"], run)


def plan(a, run):
    require(matches(a.name, r"[a-z][a-z0-9-]{0,18}[a-z0-9]"), "invalid project name")
    require(matches(a.origin, r"https://[A-Za-z0-9.-]+") and
            all(matches(x, r"[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?")
                for x in a.origin[8:].split(".")), "expected HTTPS project domain")
    require(20 <= a.disk <= 500 and 0 <= a.max_workers <= 99 and a.budget >= 0,
            "invalid disk, budget or worker count")
    p = dict(name=a.name, profile=a.profile, region=a.region, instanceType=a.instance_type,
             diskGiB=a.disk, instanceId=a.existing, zone=a.zone, mode=a.mode, origin=a.origin,
             maxWorkers=a.max_workers, budgetCents=a.budget)
    p.update(discover(p, run))
    p["nodes"] = list(HOSTS[int(bool(a.existing)):COUNT[a.mode]])
    p["fixedCents"] = len(p["nodes"]) * p["hourlyCents"]
    p["peakCents"] = p["fixedCents"] + p["maxWorkers"] * p["hourlyCents"]
    p["publicKey"] = public_key(a.state)
    p["bucket"] = "sbi-" + p["name"] + "-" + digest(p)[:16]
    p["bindController"] = bool(p["maxWorkers"])
    if p["bindController"] and p["existing"]:
        ensure_unbound(p, run, p["instanceId"])
    p["attachProjectGroup"] = bool(p["existing"] and (p["nodes"] or p["maxWorkers"]))
    import aliyun_boot
    p["installerSHA256"] = aliyun_boot.release_digest()
    p["template"] = aliyun_stack.template(p)
    api(p, run, "ros", "ValidateTemplate", TemplateBody=encode(p["template"]))
    p["expires"] = int(time.time()) + 1800
    return p


def api(p, run, service, action, **options):
    argv = ["aliyun", service, action, "--profile", p["profile"], "--region", p["region"]]
    if service == "ros":
        options["RegionId"] = p["region"]
    for k, v in options.items():
        argv.extend(["--" + k, str(v)])
    data = run(argv)
    require(isinstance(data, dict) and data.get("RequestId") and not data.get("Code"),
            "unconfirmed " + action)
    return data


def ensure_unbound(p, run, ident):
    identities = api(p, run, "ecs", "DescribeInstanceRamRole", RegionId=p["region"],
                     InstanceIds=encode([ecs._instance_id(ident)]))
    require(identities["TotalCount"] == 0, "refusing to replace an existing instance role")


def stack(root, p, stage, template, run):
    path = root / (stage + ".json")
    name = "sbi-" + p["name"] + "-" + stage
    token = str(uuid.uuid5(uuid.NAMESPACE_URL, digest([p, stage, template])))
    if not path.exists():
        api(p, run, "ros", "ValidateTemplate", TemplateBody=encode(template))
        save(path, dict(token=token, started=int(time.time())))
    job = json.loads(path.read_text())
    require(job["token"] == token, "stack inputs changed; reconcile original operation")
    if "id" not in job:
        require(0 <= time.time() - job["started"] < 1800 and
                (stage != "base" or time.time() < p["expires"]), "submission uncertain or expired, inspect ROS")
        result = api(p, run, "ros", "CreateStack", StackName=name, ClientToken=token,
                     TimeoutInMinutes=40, DisableRollback="true", TemplateBody=encode(template))
        require(matches(result.get("StackId"), r"[A-Za-z0-9-]{1,80}"), "missing ROS stack ID")
        job["id"] = result["StackId"]
        save(path, job)
    for _ in range(250):
        result = api(p, run, "ros", "GetStack", StackId=job["id"])
        require(result.get("StackId") == job["id"] and result.get("StackName") == name,
                "wrong ROS stack")
        if result.get("Status") == "CREATE_COMPLETE":
            outputs = result["Outputs"]
            values = {x["OutputKey"]: x["OutputValue"] for x in outputs}
            require(len(values) == len(outputs) and values.keys() == template["Outputs"].keys(),
                    "invalid ROS outputs")
            return values
        require(result.get("Status") in ("CREATE_IN_PROGRESS", "CREATE_PENDING"),
                "stack not ready; inspect ROS events and retained billable resources")
        time.sleep(10)
    raise ValueError("ROS still pending, retry the same operation")


def storage(root, p, run):
    path = root / "storage.json"
    if not path.exists():
        # CreateAccessKey has no idempotency token. Never silently issue a second key.
        save(path, {"pending": True})
        data = api(p, run, "ram", "CreateAccessKey", UserName="sbi-" + p["name"] + "-storage")
        key = data["AccessKey"]
        require(key.get("Status") == "Active" and key.get("AccessKeyId") and key.get("AccessKeySecret"),
                "invalid storage credential")
        save(path, {k: key[k] for k in ("AccessKeyId", "AccessKeySecret")})
    key = json.loads(path.read_text())
    require(not key.get("pending"), "storage key issuance uncertain; reconcile in RAM before proceeding")
    return key


def apply(a, p, run):
    import aliyun_boot as boot
    import aliyun_delivery as delivery
    root = a.state
    require(a.approve == digest(p), "approval must match this exact plan")
    require(p["peakCents"] <= p["budgetCents"], "estimated ECS cost exceeds budget")
    require(p["installerSHA256"] == boot.release_digest(), "installer changed; restore approved release")
    require(public_key(root) == p["publicKey"] and p["template"] == aliyun_stack.template(p),
            "deployment key or template changed")
    client = inventory._Inventory(p["profile"], p["region"], p["instanceType"], p["diskGiB"], run)
    require(client.account() == p["accountId"], "Aliyun account changed")
    if p["existing"] and not (root / "base.json").exists():
        require(client.anchor(p["instanceId"]) == (p["zone"], p["existing"]), "existing ECS changed")
    if (root / "done.json").exists():
        return json.loads((root / "done.json").read_text())
    archive = boot.package(root, a.bundle, a.digest, controller=p["bindController"])
    assistant = delivery.Assistant(p, run)
    base = root / "base.json"
    if not base.exists() or "id" not in json.loads(base.read_text()):
        require(time.time() < p["expires"], "plan expired; repeat plan")
        require(all(p[k] == v for k, v in discover(p, run).items()), "inventory or price changed; replan")
        if p["existing"]:
            boot.probe(assistant, p["instanceId"], p["name"], fresh=True)
    outputs = stack(root, p, "base", p["template"], run)
    require(outputs["Bucket"] == p["bucket"] and outputs["StorageUserName"] == "sbi-"+p["name"]+"-storage",
            "unexpected storage identity")
    if p["existing"]:
        extra = outputs["SecurityGroupId"] if p["attachProjectGroup"] else None
        if extra:
            require(matches(extra, ecs._FIELDS["securityGroupId"]) and extra != p["existing"]["securityGroupId"]
                    and outputs["VpcId"] == p["existing"]["vpcId"], "invalid project network")
            try:
                client.anchor(p["instanceId"], extra)
            except ValueError:
                # A lost JoinSecurityGroup reply is safe to resume only after a fresh membership check.
                require(client.anchor(p["instanceId"]) == (p["zone"], p["existing"]), "existing ECS changed")
                api(p, run, "ecs", "JoinSecurityGroup", RegionId=p["region"],
                    InstanceId=p["instanceId"], SecurityGroupId=extra)
        require(client.anchor(p["instanceId"], extra) == (p["zone"], p["existing"]),
                "existing ECS changed during provisioning")
    key = storage(root, p, run)
    cluster, worker = boot.install(p, outputs, assistant, key, archive, a.digest)
    result = dict(cluster=cluster, installed=True, instances=p["nodes"], purchasesEnabled=False)
    if p["maxWorkers"]:
        ident = ecs._instance_id(outputs["DataAId"])
        require(p["bindController"] and (not p["existing"] or ident == p["instanceId"]), "wrong controller host")
        if not (root / "workers.json").exists():
            ensure_unbound(p, run, ident)
        inputs = dict(p, controllerInstanceId=ident, anchorIp=outputs["DataAIp"], workerPublicKey=worker, cluster=cluster,
                      vpcId=outputs["VpcId"], vSwitchId=outputs["VSwitchId"],
                      securityGroupId=outputs["SecurityGroupId"])
        group = stack(root, p, "workers", aliyun_ess_stack.template(inputs), run)
        checked = boot.check_group(inputs, group, run)
        boot.connect_controller(inputs, group, assistant, a.digest, checked)
        result["workers"] = group
    save(root / "done.json", result)
    return result


def execute(a, run=ecs._cli):
    root = a.state.absolute()
    root.mkdir(mode=0o700, parents=True, exist_ok=True)
    s = root.lstat()
    require(root.resolve() == root and stat.S_ISDIR(s.st_mode) and s.st_uid == os.geteuid()
            and stat.S_IMODE(s.st_mode) == 0o700, "use a private 0700 state directory")
    a.state = root
    with (root / "lock").open("a") as lock:
        fcntl.flock(lock.fileno(), fcntl.LOCK_EX | fcntl.LOCK_NB)
        path = root / "plan.json"
        if a.action == "plan":
            require(not (root / "base.json").exists(), "deployment started; reuse the same apply")
            p = plan(a, run)
            require(p["accountId"] == getattr(a, "expected_account", p["accountId"]), "account changed")
            save(path, p)
        else:
            p = json.loads(path.read_text())
        if a.action == "apply":
            return apply(a, p, run)
        return dict(approval=digest(p), plan={k:v for k,v in p.items() if k not in ("template","publicKey")},
                    withinBudget=p["peakCents"] <= p["budgetCents"], currency="CNY",
                    excluded=["existing instances", "OSS", "traffic", "other services"],
                    stacks={k:json.loads((root / (k+".json")).read_text()).get("id","pending")
                            for k in ("base","workers") if (root / (k+".json")).exists()},
                    completed=(root / "done.json").exists())


def parser():
    cli = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    actions = cli.add_subparsers(dest="action", required=True)
    for action in ("plan", "status", "apply"):
        cmd = actions.add_parser(action, allow_abbrev=False)
        cmd.add_argument("--state", type=Path, required=True)
        if action == "plan":
            cmd.add_argument("--profile", default="default")
            cmd.add_argument("--name", required=True)
            cmd.add_argument("--region", required=True)
            cmd.add_argument("--origin", required=True)
            cmd.add_argument("--zone")
            cmd.add_argument("--existing", help="existing clean ECS ID; never replace or release")
            cmd.add_argument("--mode", choices=COUNT, default="single")
            cmd.add_argument("--instance-type", default="ecs.g7.xlarge")
            cmd.add_argument("--disk", type=int, default=100)
            cmd.add_argument("--max-workers", type=int, default=2)
            cmd.add_argument("--budget", type=int, required=True, help="new ECS estimate limit in CNY cents/hour")
        if action == "apply":
            cmd.add_argument("--bundle", type=Path, required=True)
            cmd.add_argument("--digest", required=True)
            cmd.add_argument("--approve", required=True, help="exact reviewed plan SHA256; creates billable resources")
    return cli


if __name__ == "__main__":
    os.umask(0o077)
    try:
        print(json.dumps(execute(parser().parse_args()), indent=2))
    except ValueError as exc:
        sys.exit("Aliyun: " + str(exc))
    except (KeyError, TypeError, OSError, subprocess.SubprocessError, ImportError) as exc:
        sys.exit("Aliyun: " + type(exc).__name__ + "; inspect local state and ROS events before retry")
