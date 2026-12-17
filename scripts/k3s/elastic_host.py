"""Explicit single-host install for a prepared PostgreSQL project. No cloud authorization."""
import argparse
import base64
import json
import os
from pathlib import Path
import platform
import secrets
import stat
import subprocess

import autoscale
import bundle
import checkpoint
import compute
import elastic
import elastic_pg
import keda
import metrics
import release
import workloads

HERE = Path(__file__).resolve().parent
OWNER = "supabase-manager.io/elastic-install"


def read_secret(directory):
    data = {}
    for key in ("PGRST_DB_URI", "PGRST_JWT_SECRET", "pg-ca.crt"):
        with os.fdopen(os.open(directory/key, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK), "rb") as f:
            info = os.fstat(f.fileno())
            compute.require(stat.S_ISREG(info.st_mode) and info.st_uid == os.geteuid()
                            and not info.st_mode & 0o077 and 0 < info.st_size <= 65536,
                            "expected private nonempty database input: " + key)
            value = f.read(65537)
        compute.require(len(value) == info.st_size and (key == "pg-ca.crt" or value.strip() == value),
                        "database input changed or contains surrounding whitespace")
        data[key] = base64.b64encode(value).decode()
    return data


def matches(actual, expected):
    if isinstance(expected, dict):
        return isinstance(actual, dict) and all(matches(actual.get(k), v) for k, v in expected.items())
    if isinstance(expected, list):
        return isinstance(actual, list) and len(actual) == len(expected) and all(
            matches(a, b) for a, b in zip(actual, expected))
    return actual == expected


def create(call, kind, name, owner, **fields):
    ref = kind.lower() + "/" + name
    raw = call("get", ref, "--ignore-not-found", "-o", "json")
    if raw:
        obj = json.loads(raw)
        meta = obj["metadata"]
        compute.require(meta.get("annotations", {}).get(OWNER) == owner and not meta.get("deletionTimestamp")
                        and all((matches(obj.get(k), v) if k == "spec" else obj.get(k) == v) for k, v in fields.items()), "refusing to adopt or replace " + ref)
        return
    obj = dict(apiVersion="apps/v1" if kind == "Deployment" else "v1", kind=kind, metadata=dict(name=name, annotations={OWNER: owner}), **fields)
    call("create", "-f", "-", body=json.dumps(obj).encode())


def is_root():
    return os.geteuid() == 0


def bootstrap(args):
    compute.require(is_root() and args.kubeconfig == "/etc/rancher/k3s/k3s.yaml",
                    "bootstrap requires root and the local K3s kubeconfig")
    compute.require(all((args.bundle, args.digest, args.public_origin, args.state,
                         args.certificate_file, args.certificate_key_file)), "missing host installation inputs")
    compute.require(args.certificate_file.is_file() and args.certificate_key_file.is_file(),
                    "missing Manager certificate or key")
    elastic.inputs(args)
    starter = getattr(args,"starter",False)
    initialize = getattr(args, "init_postgres", False) or getattr(args, "init_supabase", False)
    compute.require(initialize != bool(args.db_files), "choose --db-files, --init-supabase or --init-postgres")
    secret = None if initialize else read_secret(args.db_files)
    arch = {"x86_64": "amd64", "aarch64": "arm64"}.get(platform.machine(), platform.machine())
    bundle.verify(argparse.Namespace(bundle=args.bundle, arch=arch, digest=args.digest))
    images = bundle.check_workloads(args.bundle/"workloads.tar", arch)
    required = {workloads.REST_IMAGE, workloads.FUNCTIONS_IMAGE, metrics.ENVOY, metrics.PROMETHEUS, *keda.IMAGES}
    if getattr(args, "init_supabase", False):
        from urllib.parse import urlsplit
        origin = urlsplit(args.project_origin or "")
        compute.require(origin.scheme == "https" and origin.hostname and "@" not in origin.netloc
                        and origin.port != 0 and not any(c.isspace() for c in args.project_origin)
                        and not (origin.query or origin.fragment or origin.path), "use --project-origin https://api.example.com")
        compute.require(all((elastic_pg.TEMPLATE/name).is_file() for name in elastic_pg.SCRIPTS),
                        "missing Supabase initialization SQL")
        services = elastic_pg.elastic_services
        options = services.options(args)
        if options.get("shared"):
            services.shared_files(args.s3_files)
        imageset = dict(services.IMAGES)
        if options.get("site"):
            imageset["auth"] = services.SOCIAL_AUTH
        required.update(imageset.values())
    if initialize:
        required.add(elastic_pg.IMAGE)
    compute.require(required <= images, "offline bundle missing elastic images")
    with checkpoint.locked(args.state) as journal:
        record = journal.read()
        project = args.project_origin if getattr(args, "init_supabase", False) else None
        if record is None:
            record = dict(project=project, operation=secrets.token_hex(16), identity=args.digest,
                          namespace=args.namespace, name=args.name, initialize=initialize, starter=starter)
            journal.write(record)
        compute.require(record.get("starter",False) == starter, "starter profile changed")
        compute.require(record.get("project") == project, "project origin or database mode changed")
        compute.require(record.get("initialize", False) == initialize, "database mode changed")
        compute.require((record["identity"], record["namespace"], record["name"]) ==
                        (args.digest, args.namespace, args.name), "host installation changed")
        if not record.get("manager"):
            subprocess.run([str(HERE.parent/"install-supabase-manager.sh"), "--non-interactive",
                            "--mode", "standalone", "--public-origin", args.public_origin,
                            "--certificate-file", str(args.certificate_file),
                            "--certificate-key-file", str(args.certificate_key_file)], check=True)
            record["manager"] = True
            journal.write(record)
        subprocess.run(["bash", str(HERE/"bootstrap.sh"), "init", "--bundle", str(args.bundle),
                        "--digest", args.digest, *(["--starter"] if starter else [])], check=True)
        call = release.kubectl(args.kubeconfig, args.namespace)
        uid = json.loads(call("get", "namespace/kube-system", "-o", "json"))["metadata"]["uid"]
        compute.require(record.get("cluster", uid) == uid, "cluster replaced")
        record["cluster"] = uid
        journal.write(record)
        initial = autoscale.wait(lambda: compute.initial_policy(uid, compute.nodes.discover(call), starter=starter))
        create(call, "Namespace", args.namespace, record["operation"])
        if initialize:
            elastic_pg.install(call, args, record, journal, initial["anchor"], create)
        else:
            create(call, "Secret", args.secret, record["operation"], immutable=True, data=secret)
        app = argparse.Namespace(**vars(args))
        app.state = args.state.with_name(args.state.name + ".app")
        app.action = "plan"
        app.digest = elastic.install(app)["digest"]
        app.action = "install"
        return elastic.install(app)
