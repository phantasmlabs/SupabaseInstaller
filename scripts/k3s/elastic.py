"""Install the elastic application layer on an initialized single-server K3s cluster."""
import argparse
import hashlib
import json
import os
import re
from pathlib import Path
import sys

sys.path.insert(0, str(Path(__file__).resolve().parent))
import autoscale
import checkpoint
import compute
import keda
import release
import scaling
import workloads


def resources(allocatable):
    # Initial requests: 3 KEDA, 2 meters, Prometheus, REST and Functions.
    # Leave room for CoreDNS plus host services before deploying anything.
    cpu = allocatable["cpu"]
    memory = re.fullmatch(r"(\d+)(Ki|Mi|Gi)?", allocatable["memory"])
    compute.require(memory and re.fullmatch(r"\d+m?", cpu), "unsupported node resource quantity")
    millicores = int(cpu[:-1]) if cpu.endswith("m") else int(cpu) * 1000
    size = int(memory[1]) * {None: 1, "Ki": 1024, "Mi": 1024**2, "Gi": 1024**3}[memory[2]]
    compute.require(millicores >= 1800 and size >= 2156 * 1024**2 and int(allocatable["pods"]) >= 9,
                    "insufficient allocatable resources for elastic baseline and host reserve")


def inputs(args):
    ns, name = args.namespace, args.name
    app = workloads.render(ns, name, args.secret, args.functions_dir, pool=args.pool)
    policy = scaling.render(ns, name, pool=args.pool, budget=args.budget, rest_max=args.rest_max,
                            rest_rps=args.rest_rps, functions_max=args.functions_max,
                            functions_rps=args.functions_rps, stabilization=args.stabilization)
    manifest = keda.render(args.keda_manifest.read_bytes())
    return app, policy, manifest


def install(args):
    ns, name = args.namespace, args.name
    app, policy, manifest = inputs(args)
    call = release.kubectl(args.kubeconfig, ns)
    uid = json.loads(call("get", "namespace/kube-system", "-o", "json"))["metadata"]["uid"]
    initial = compute.initial_policy(uid, compute.nodes.discover(call), starter=getattr(args,"starter",False))
    node = json.loads(call("get", "node/" + initial["anchor"]["name"], "-o", "json"))
    compute.require(node["metadata"]["uid"] == initial["anchor"]["uid"], "node changed during preflight")
    resources(node["status"]["allocatable"])
    revision = call("get", "secret/" + args.secret, "-o",
                    "jsonpath={.metadata.uid}/{.metadata.resourceVersion}").decode()
    compute.require(re.fullmatch(r"[^/]+/[^/]+", revision), "database secret revision missing")
    keys = call("get", "secret/" + args.secret, "-o",
                'go-template={{range $k,$v := .data}}{{if $v}}{{$k}}{{" "}}{{end}}{{end}}')
    compute.require({b"PGRST_DB_URI", b"PGRST_JWT_SECRET", b"pg-ca.crt"} <= set(keys.split()),
                    "incomplete database secret")
    identity = hashlib.sha256(json.dumps([initial, revision, app, policy, keda.SHA256], sort_keys=True).encode()).hexdigest()
    if args.action == "plan":
        return dict(policy=initial, digest=identity, cloud=False)
    compute.require(args.digest == identity, "plan changed; inspect the new plan before installing")
    with checkpoint.locked(args.state) as journal:
        record = journal.read()
        if record is None:
            record = dict(identity=identity, namespace=ns, name=name, stage="prepared")
            journal.write(record)
        compute.require(record["identity"] == identity, "different installation in this journal")
        if record["stage"] == "prepared":
            keda.install(keda.kubectl(args.kubeconfig), manifest)
            record["stage"] = "keda"
            journal.write(record)
        if record["stage"] == "keda":
            record["release"] = release.publish(app, args.secret, call)
            record["stage"] = "published"
            journal.write(record)
        if record["stage"] == "published":
            autoscale.enable(call, ns, name, policy)
            record["stage"] = "enabled"
            journal.write(record)
        compute.require(record["stage"] == "enabled" and scaling.controllers(call, ns, name, ready=True),
                        "scaling controllers unavailable")
        return dict(policy=initial, release=record["release"], stage="enabled", cloud=False)


def main():
    os.umask(0o077)
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    parser.add_argument("action", choices=("plan", "install", "bootstrap"))
    for field in ("kubeconfig", "namespace", "name", "secret"):
        parser.add_argument("--"+field, required=True)
    for field in ("keda-manifest", "functions-dir"):
        parser.add_argument("--"+field, required=True, type=Path)
    for field in ("pool", "budget", "rest-max", "rest-rps", "functions-max", "functions-rps"):
        parser.add_argument("--"+field, type=int, required=True)
    parser.add_argument("--stabilization", type=int, default=120)
    parser.add_argument("--digest")
    parser.add_argument("--state", type=Path)
    for field in ("bundle", "db-files", "certificate-file", "certificate-key-file"):
        parser.add_argument("--"+field, type=Path)
    parser.add_argument("--public-origin")
    parser.add_argument("--project-origin")
    parser.add_argument("--social-site-origin")
    parser.add_argument("--starter",action="store_true",help="two protected data servers and independent etcd voter")
    parser.add_argument("--manual-linking",action="store_true")
    parser.add_argument("--allow-signup",action="store_true")
    parser.add_argument("--s3-files",type=Path)
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--init-postgres", action="store_true")
    mode.add_argument("--init-supabase", action="store_true")
    args = parser.parse_args()
    if (args.social_site_origin or args.s3_files or args.manual_linking or args.allow_signup) and not args.init_supabase:
        parser.error("application options require --init-supabase")
    if (args.init_postgres or args.init_supabase) and args.action != "bootstrap":
        parser.error("database initialization requires bootstrap")
    if args.action == "install" and not (args.digest and args.state):
        parser.error("install requires --digest and --state")
    try:
        if args.action == "bootstrap":
            import elastic_host
            result = elastic_host.bootstrap(args)
        else:
            result = install(args)
        print(json.dumps(result))
    except (ValueError, OSError, KeyError, TypeError) as exc:
        parser.error(str(exc))


if __name__ == "__main__":
    main()
