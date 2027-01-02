"""Publish a private release or restore a previously recorded release by digest."""
import argparse
import hashlib
import json
from pathlib import Path
import subprocess
import sys

sys.path.insert(0, str(Path(__file__).resolve().parent))
import workloads
import topology


def get_named(call, namespace, refs, *, timeout=6):
    """Read fixed, fully named objects in one kubectl invocation. Order is unspecified."""
    if len(refs) < 2 or len(set(refs)) != len(refs):
        raise ValueError("ambiguous resource set")
    result = json.loads(call("get", *refs, "-o", "json", timeout=timeout))
    items = result["items"]
    if not isinstance(items, list) or result.get("metadata", {}).get("continue"):
        raise ValueError("incomplete resource set")
    found = {}
    for item in items:
        meta = item["metadata"]
        key = item["kind"].lower() + "/" + meta["name"]
        expected = None if item["kind"] == "Namespace" else namespace
        if (key not in refs or key in found or meta.get("namespace") != expected
                or meta.get("deletionTimestamp") or not meta.get("uid")):
            raise ValueError("unexpected resource identity")
        found[key] = item
    if len(found) != len(refs):
        raise ValueError("missing resource")
    return found


def kubectl(config, namespace):
    if not Path(config).is_absolute():
        raise ValueError("use an absolute kubeconfig path")
    prefix = ["kubectl", "--kubeconfig", config, "--namespace", namespace]

    def call(*args, body=None, timeout=None):
        try:
            result = subprocess.run(prefix + list(args), input=body or b"", stdout=subprocess.PIPE,
                                    stderr=subprocess.PIPE, timeout=timeout or (210 if args[0] == "rollout" else 45))
        except (OSError, subprocess.TimeoutExpired):
            raise ValueError("kubectl unavailable or timed out") from None
        if result.returncode:
            # Admission errors can include function source or secret values.
            raise ValueError("kubectl " + " ".join(args) + " failed; check RBAC, events and pod status")
        return result.stdout
    call.kube_target = (Path(config), namespace)
    return call


def publish(manifest, secret, call, expected=None):
    raw = json.dumps(manifest, sort_keys=True, separators=(",", ":")).encode()
    digest = hashlib.sha256(raw).hexdigest()
    if expected is not None and expected != digest:
        raise ValueError("release digest mismatch; restore the exact original inputs and renderer")
    keys = call("get", "secret/" + secret, "-o",
                'go-template={{range $k,$v := .data}}{{if $v}}{{$k}}{{" "}}{{end}}{{end}}')
    if not {b"PGRST_DB_URI", b"PGRST_JWT_SECRET", b"pg-ca.crt"} <= set(keys.split()):
        raise ValueError("missing database URI, JWT verifier or PostgreSQL CA")
    deployments = []
    bindings = []
    for item in manifest["items"]:
        meta = item["metadata"]
        ref = item["kind"].lower() + "/" + meta["name"]
        existing = call("get", ref, "--ignore-not-found", "-o", "json")
        if existing:
            old = json.loads(existing)
            if topology.AUTOSCALE in old["metadata"].get("annotations", {}):
                raise ValueError("disable K3s autoscaling before publishing a manual release")
            labels = old["metadata"].get("labels", {})
            if any(labels.get(k) != v for k, v in meta["labels"].items()):
                raise ValueError("refusing to adopt " + ref)
            if item["kind"] == "Service" and old["spec"]["type"] != "ClusterIP":
                raise ValueError("expected a private service")
            if item["kind"] == "ConfigMap" and old.get("data") != item["data"]:
                raise ValueError("function content mismatch")
        if item["kind"] == "Deployment":
            deployments.append(ref)
            bindings.append(old["metadata"].get("annotations", {}).get(topology.PLACEMENT) if existing else None)
    effective = topology.preserve_release(call, manifest, bindings)
    if effective is not manifest:
        raw = json.dumps(effective, sort_keys=True, separators=(",", ":")).encode()
    apply = ("apply", "--server-side", "--field-manager=sbi-k3s", "-f", "-")
    call(*apply, "--dry-run=server", body=raw)
    call(*apply, body=raw)
    for ref in deployments:
        call("rollout", "status", ref, "--timeout=180s")
    return digest


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=("deploy", "rollback"))
    parser.add_argument("--kubeconfig", required=True)
    parser.add_argument("--release", help="SHA256 printed by the earlier successful deployment")
    for flag in ("namespace", "name", "secret"):
        parser.add_argument("--" + flag, required=True)
    parser.add_argument("--functions-dir")
    parser.add_argument("--rest-replicas", type=int, default=1)
    parser.add_argument("--functions-replicas", type=int, default=1)
    parser.add_argument("--pool", type=int, default=8)
    args = parser.parse_args()
    if args.action == "rollback" and not args.release:
        parser.error("rollback requires --release")
    try:
        manifest = workloads.render(args.namespace, args.name, args.secret, args.functions_dir,
                                    args.rest_replicas, args.functions_replicas, args.pool)
        print(publish(manifest, args.secret, kubectl(args.kubeconfig, args.namespace), args.release))
    except (ValueError, OSError, KeyError) as error:
        parser.error(str(error))


if __name__ == "__main__":
    main()
