"""Install the first Elastic HA host and its project-scoped Manager join service."""
import argparse
import fcntl
import grp
import json
import os
from pathlib import Path
import pwd
import re
import runpy
import secrets
import socket
import subprocess
import sys
import tempfile
import time

HERE = Path(__file__).resolve().parent
if __name__ == "__main__":
    sys.path.insert(0, str(HERE))

import aliyun_host
import bundle
import checkpoint
import elastic_pg
import elastic_services
import release
import ssh_deploy
import standard_deploy
import standard_host
import v3
from bundle import require
from standard_images import required_images

DEPLOY = HERE.parents[1] / "deploy"
SYSTEM = Path("/etc/systemd/system")
CONFIG = Path("/etc/sbi/manager")
STATE = Path("/var/lib/sbi/v3")


def validate(args):
    require(re.fullmatch(ssh_deploy.NAME, args.project)
            and re.fullmatch(r"[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?", args.namespace)
            and args.namespace != "default" and not args.namespace.startswith("kube-"),
            "invalid project or reserved namespace")
    require(re.fullmatch(r"https://[a-zA-Z0-9.-]+(:[0-9]+)?", args.project_origin),
            "expected HTTPS project origin")


def install_project(call, args, node, state):
    """A crash after creating the namespace must never allow adoption of another tenant."""
    validate(args)
    name, ns = args.project, args.namespace
    def meta(ref):
        obj = json.loads(call("get", ref, "-o", "json"))["metadata"]
        require(obj.get("uid") and not obj.get("deletionTimestamp"), "unavailable project object")
        return obj

    cluster = meta("namespace/kube-system")["uid"]
    with checkpoint.locked(state.with_name("." + state.name + "-standard")) as bootstrap:
        plan = bootstrap.read()
        record = checkpoint.snapshot(state) if state.exists() else None
        requested = dict(project=name, namespace=ns, cluster=cluster, node=node, origin=args.project_origin)
        raw = call("get", "namespace/" + ns, "--ignore-not-found", "-o", "json")
        if not plan:
            require(record or not raw, "refusing to adopt an unmanaged namespace")
            plan = dict(identity=requested, operation=secrets.token_hex(16), created=not record)
        require(plan["identity"] == requested, "first host binding changed")
        if record:
            ident = record["identity"]
            require(record["name"] == name and record["namespace"] == ns
                    and ident.get("single") and ident["origin"] == args.project_origin
                    and ident["cluster"] == cluster and ident["db"]["name"] == node
                    and ident["db"]["uid"] == meta("node/" + node)["uid"],
                    "existing project or anchor identity changed")
        labels = {"sbi-standard-owner": plan["operation"]}
        if not raw:
            require(plan["created"] and not record and "uid" not in plan, "project namespace lost")
            bootstrap.write(plan)
            spec = dict(apiVersion="v1", kind="Namespace", metadata=dict(name=ns, labels=labels))
            raw = call("create", "-f", "-", "-o", "json", body=json.dumps(spec).encode())
        m = json.loads(raw)["metadata"]
        require(m["name"] == ns and m["uid"] and not m.get("deletionTimestamp")
                and (not plan["created"] or labels.items() <= m.get("labels", {}).items())
                and (not record or record["identity"]["namespaceUID"] == m["uid"])
                and plan.setdefault("uid", m["uid"]) == m["uid"], "foreign project namespace")
        if not record or not record.get("installed"):
            require("installed" not in plan, "previously installed state lost")
            bootstrap.write(plan)
            options = argparse.Namespace(
                name=name, namespace=ns, authorize_cluster=cluster, database_node=node, application_node=node,
                s3_files=args.s3_files, init_supabase=True, functions_dir=None, project_origin=args.project_origin,
                social_site_origin=args.project_origin, manual_linking=True, allow_signup=False,
                single=True, replica_node=[], reader_node=[], read_policy=None)
            with checkpoint.locked(state, reader_journal=True) as journal:
                v3.install(call, options, journal)
                record = journal.read()
        require(record.get("installed") and plan.setdefault("installed", record["operation"]) == record["operation"]
                and meta("deployment/" + name + "-pg").get("annotations", {}).get(
                    elastic_pg.OWNER) == record["operation"], "database ownership changed")
        if bootstrap.read() != plan:
            bootstrap.write(plan)
        if getattr(args, "entry_config", None):
            import standard_binding
            standard_binding.install(args.entry_config, checkpoint.snapshot(state))
        return record


def preflight(args):
    import standard_binding
    import v3_metrics
    validate(args)
    config = {}
    if args.entry_config:
        config = json.loads(args.entry_config.read_bytes())
        state = STATE / args.project
        standard_binding.preflight(config, checkpoint.snapshot(state) if state.exists() else None)
    args.arch = "amd64"  # worker_bundle currently only supports amd64.
    manifest = bundle.manifest(args)
    require("workloads.tar" in manifest["files"], "missing offline workload archive")
    tags = bundle.check_workloads(args.bundle / "workloads.tar", args.arch)
    expected = required_images(config) | {v3_metrics.PROMETHEUS}
    missing = expected - tags
    require(not missing, "missing standard images: " + ", ".join(sorted(missing)))
    elastic_pg.supabase_sql.read()
    if not (STATE / args.project).exists() or not (checkpoint.snapshot(STATE / args.project) or {}).get("installed"):
        elastic_services.shared_files(args.s3_files)
    return expected


def wait_images(expected, timeout=300):
    deadline = time.monotonic() + timeout
    while True:
        names = subprocess.check_output(["k3s", "ctr", "images", "ls", "-q"], timeout=30, text=True)
        missing = expected - {tag.removeprefix("docker.io/").removeprefix("library/")
                              for tag in names.splitlines()}
        if not missing:
            return
        require(time.monotonic() < deadline, "K3s image import incomplete: " + ", ".join(sorted(missing)))
        time.sleep(2)


def private_directory(path, mode=0o700):
    path.mkdir(mode=mode, parents=True, exist_ok=True)
    require(path.resolve() == path and not path.stat().st_uid and not path.stat().st_mode & 0o022,
            "unsafe installation directory " + str(path))


def service_accounts():
    for group in ("sbi-manager", "sbi-project-join"):
        try:
            grp.getgrnam(group)
        except KeyError:
            subprocess.run(["groupadd", "--system", group], check=True)
    name = "sbi-project-join"
    try:
        pwd.getpwnam(name)
    except KeyError:
        subprocess.run(["useradd", "--system", "--no-create-home", "--gid", name,
                        "--shell", "/usr/sbin/nologin", name], check=True)
    require(pwd.getpwnam(name).pw_uid and grp.getgrnam(name).gr_gid and grp.getgrnam("sbi-manager").gr_gid,
            "expected dedicated service users and groups")


def publish_bundle(args):
    # ProtectHome and PrivateTmp hide operator staging paths from both services.
    if args.bundle == standard_host.DIRECT:
        return args.bundle
    root = Path("/opt/sbi/standard-offline")
    if not root.exists():
        root.mkdir(mode=0o700)
        root.chmod(0o711)
    private_directory(root)
    require(bundle.DIGEST.fullmatch(args.digest), "expected pinned release digest")
    dest = root / args.digest
    if not dest.exists():
        with tempfile.TemporaryDirectory(dir=root) as tmp:
            args.snapshot = Path(tmp) / "offline"
            bundle.snapshot(args)
            for item in [*args.snapshot.iterdir(), args.snapshot]:
                os.chown(item, 0, grp.getgrnam("sbi-project-join").gr_gid)
                item.chmod(0o750 if item.is_dir() else 0o640)
            args.snapshot.rename(dest)
    else:
        bundle.verify(argparse.Namespace(bundle=dest, arch=args.arch, digest=args.digest))
    args.bundle = dest
    for source in (dest / bundle.MANIFEST, HERE / "project_servers.py", *elastic_pg.supabase_sql.sources()):
        subprocess.run(["runuser", "-u", "sbi-project-join", "--", "test", "-r", str(source)], check=True)
    return dest


def join_settings(record, directory, digest, gid):
    identity = record["identity"]
    flags = dict(project=record["name"], namespace=record["namespace"],
                 namespace_uid=identity["namespaceUID"], cluster=identity["cluster"],
                 operation=record["operation"], server=identity["db"]["ip"])
    env = {"SBI_JOIN_" + k.upper(): v for k, v in flags.items()}
    env.update(SBI_OFFLINE_DIR=str(directory), SBI_BUNDLE_DIGEST=digest, SBI_MANAGER_GID=str(gid))
    require(all(re.fullmatch(r"[a-zA-Z0-9_./-]+", v) for v in env.values()), "invalid join environment")
    flags.update(bundle=str(directory), digest=digest)
    argv = [str(HERE / "project_servers.py")]
    for key, val in flags.items():
        argv.extend(["--" + key.replace("_", "-"), val])
    return env, argv


def services(record, directory, digest, *, verify_entry=False):
    env, argv = join_settings(record, directory, digest, grp.getgrnam("sbi-manager").gr_gid)
    private_directory(CONFIG)
    path = CONFIG / "join.env"
    if path.exists():
        require(not path.is_symlink() and path.stat().st_uid == os.geteuid() and not path.stat().st_mode & 0o077,
                "insecure join.env")
        lines = [line.split("=", 1) for line in path.read_text().splitlines()
                 if line.strip() and not line.startswith("#")]
        require(len(lines) == len(dict(lines)) and env.items() <= dict(lines).items(),
                "existing join service has a different project, bundle or cluster")
    else:
        aliyun_host._write_once(path, "".join(f"{k}={v}\n" for k,v in env.items()).encode())
    for unit in ("sbi-project-servers.service", "sbi-project-guard.socket", "sbi-project-guard@.service"):
        body = (DEPLOY / unit).read_text().replace("/opt/sbi/scripts/k3s", str(HERE))
        if unit == "sbi-project-guard@.service":
            # Permit only the explicit per-operation bind mounts below this blank overlay.
            body = body.replace("InaccessiblePaths=/etc/sbi", "TemporaryFileSystem=/etc/sbi:ro")
        if unit == "sbi-project-servers.service":
            for group in ("sbi-fleet-code", "sbi-ssh-deploy"):
                try:
                    grp.getgrnam(group)
                except KeyError:
                    body = body.replace(" " + group, "")
            for f in ("manager/inventory.env", "ssh-deploy.env"):
                body = body.replace("EnvironmentFile=/etc/sbi/" + f, "EnvironmentFile=-/etc/sbi/" + f)
        aliyun_host._write_once(SYSTEM / unit, body.encode())
        (SYSTEM / unit).chmod(0o644)
    runpy.run_path(str(DEPLOY / "install-starter-ha.py"))["install"](argv)
    units = ["sbi-project-guard.socket", "sbi-project-servers.service"]
    subprocess.run(["systemctl", "enable", "--now", *units], check=True, timeout=60)
    control = Path(standard_deploy.SOCKET)
    for _ in range(30):
        if control.is_socket():
            break
        time.sleep(1)
    query = dict(cluster=record["identity"]["cluster"], namespace=record["namespace"],
                 project=record["name"], id="ha.k3s-" + record["operation"])
    starter = standard_deploy.rpc(query, dict(action="status")).get("starter", {})
    require(starter.get("phase") in ("single", "awaiting-witness", "protected")
            and (starter.get("available") or starter.get("automatic")),
            "Manager join service could not verify its guard and cluster")
    if verify_entry:
        require(starter.get("entry", {}).get("phase") in ("available", "ready"),
                "guard cannot verify the project HTTPS binding")
    return str(control)


def main():
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    for field in ("project", "namespace", "project-origin", "digest"):
        parser.add_argument("--" + field, required=True)
    for field in ("bundle", "s3-files", "entry-config"):
        parser.add_argument("--" + field, type=Path, required=field != "entry-config")
    import standard_manager_install as manager
    manager.add_arguments(parser)
    parser.add_argument("--check", action="store_true", help="Verify the release and host without installing anything")
    args = parser.parse_args()
    require(os.geteuid() == 0 and sys.platform == "linux", "run as root on the first Linux node")
    os.umask(0o077)
    os.environ["PATH"] = "/usr/local/bin:/usr/sbin:/usr/bin:/bin"
    require(HERE == Path("/opt/sbi/scripts/k3s"), "install the trusted release under /opt/sbi")
    for path in (HERE, *HERE.parents, DEPLOY):
        require(not path.stat().st_uid and not path.stat().st_mode & 0o022, "untrusted installer directory")
    fd = os.open(HERE, os.O_RDONLY | os.O_DIRECTORY)
    try:
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        execute(args, manager)
    finally:
        os.close(fd)


def execute(args, manager):
    expected = preflight(args)
    version = bundle.verify(args)
    state = STATE / args.project
    current = checkpoint.snapshot(state) if state.exists() else None
    if current:
        # Do not reset an existing or already evolved K3s installation.
        require(current["identity"].get("single") and current["name"] == args.project
                and current["namespace"] == args.namespace and Path(aliyun_host.KUBE).is_file(),
                "expected a matching first-host project and managed K3s installation")
    join = CONFIG / "join.env"
    if join.exists():
        require(current and standard_host.snapshot(join), "existing enrollment belongs to another project")
        settings = dict(line.split("=", 1) for line in join.read_text().splitlines()
                        if line.strip() and not line.startswith("#"))
        require(settings.get("SBI_JOIN_OPERATION")==current["operation"] and
                settings.get("SBI_BUNDLE_DIGEST")==args.digest, "existing enrollment or release differs")
    report = standard_host.inspect(args, current)
    if args.manager_binary:
        manager.preflight(args)
    if args.check:
        print(json.dumps(dict(project=args.project, namespace=args.namespace, check="passed",
                              version=version, manager=bool(args.manager_binary), host=report)))
        return
    private_directory(STATE)
    service_accounts()
    directory = publish_bundle(args)
    if not current:
        subprocess.run(["/bin/bash", str(HERE / "bootstrap.sh"), "init", "--starter",
                        "--bundle", str(directory), "--digest", args.digest], check=True)
    node = socket.gethostname().lower()
    call = release.kubectl(aliyun_host.KUBE, args.namespace)
    aliyun_host._wait_nodes(call, {"data-a": node})
    wait_images(expected)
    if not current:
        import runtime_catalog
        from argparse import Namespace
        lock=bundle.manifest(Namespace(bundle=directory,digest=args.digest,arch="amd64"))
        nginx=runtime_catalog.rollback_image(directory/"workloads.tar",lock["files"]["workloads.tar"])
        runtime_catalog.register(lambda *args:subprocess.check_output(["k3s",*args],text=True,timeout=30),
                                 "linux/amd64",nginx=nginx)
    record = install_project(call, args, node, state)
    with standard_host.enrollment(CONFIG, SYSTEM):
        control = services(record, directory, args.digest, verify_entry=bool(args.entry_config))
        result = manager.install(args, record, call) if args.manager_binary else None
    print(json.dumps(dict(project=args.project, namespace=args.namespace, node=node, joinSocket=control,
                          manager=result)))


if __name__ == "__main__":
    main()
