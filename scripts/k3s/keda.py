"""Install the pinned upstream KEDA release in an explicitly selected K3s cluster."""
import argparse
import hashlib
import json
from pathlib import Path
import re
import subprocess
import sys

VERSION = "2.19.0"
URL = f"https://github.com/kedacore/keda/releases/download/v{VERSION}/keda-{VERSION}.yaml"
SHA256 = "9575199b019db67a86d93e5d84ddefa7538ccd3eb71e1df0e391c0aab99b399b"
IMAGES = [f"ghcr.io/kedacore/{component}:{VERSION}" for component in
          ("keda-admission-webhooks", "keda-metrics-apiserver", "keda")]
OWNER = "supabase-manager.io/keda-release"


def render(raw):
    if hashlib.sha256(raw).hexdigest() != SHA256:
        raise ValueError(f"expected the unmodified {URL} with SHA256 {SHA256}")
    # Only this exact release is supported. Do not accept arbitrary YAML for
    # privileged cluster-wide installation or force ownership of shared APIs.
    source = raw.decode()
    if (re.findall(r"^        image: (\S+)$", source, re.M) != IMAGES
            or source.count("        imagePullPolicy: Always\n") != 3
            or source.count("\n  labels:\n") != source.count("\nkind: ")):
        raise ValueError("unexpected upstream layout")
    source = source.replace("        imagePullPolicy: Always\n", "        imagePullPolicy: Never\n")
    return source.replace("\n  labels:\n", f"\n  labels:\n    {OWNER}: '{VERSION}'\n").encode()


def kubectl(config):
    if not Path(config).is_absolute():
        raise ValueError("explicit absolute kubeconfig path required")

    def run(*args, body=None):
        try:
            result = subprocess.run(["kubectl", "--kubeconfig", config, *args], input=body or b"",
                                    stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=240)
        except (OSError, subprocess.TimeoutExpired):
            raise ValueError("kubectl missing or timed out") from None
        if result.returncode:
            raise ValueError("kubectl " + " ".join(args) + " failed; check cluster events and RBAC")
        return result.stdout
    return run


def check(run):
    for deployment in ("keda-operator", "keda-metrics-apiserver", "keda-admission"):
        run("-n", "keda", "rollout", "status", "deployment/" + deployment, "--timeout=180s")
    run("wait", "--for=condition=Established", "crd/scaledobjects.keda.sh", "--timeout=60s")
    run("wait", "--for=condition=Available", "apiservice/v1beta1.external.metrics.k8s.io", "--timeout=120s")


def install(run, manifest):
    raw = run("get", "--ignore-not-found", "-f", "-", "-o", "json", body=manifest)
    found = json.loads(raw) if raw.strip() else {"kind": "List", "items": []}
    objects = found["items"] if found.get("kind") == "List" else [found]
    for obj in objects:
        meta = obj["metadata"]
        if meta.get("labels", {}).get(OWNER) != VERSION or meta.get("deletionTimestamp"):
            raise ValueError("refusing to adopt or replace " + obj["kind"] + "/" + meta["name"])
    run("apply", "--server-side", "--field-manager=sbi-keda", "-f", "-", body=manifest)
    check(run)


def main():
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    sub = parser.add_subparsers(required=True, dest="action")
    for action in ("images", "render", "install", "check"):
        p = sub.add_parser(action, allow_abbrev=False)
        if action in ("render", "install"):
            p.add_argument("--manifest", type=Path, required=True, help=URL)
        if action in ("install", "check"):
            p.add_argument("--kubeconfig", required=True)
    args = parser.parse_args()
    if args.action == "images":
        print(*IMAGES, sep="\n")
        return
    try:
        if args.action != "check":
            if args.manifest.is_symlink() or not args.manifest.is_file():
                raise ValueError("expected a local regular manifest file")
            with args.manifest.open("rb") as src:
                manifest = render(src.read(1024 * 1024))
            if args.action == "render":
                sys.stdout.buffer.write(manifest)
                return
            install(kubectl(args.kubeconfig), manifest)
        else:
            check(kubectl(args.kubeconfig))
        print("KEDA external metrics API ready")
    except (OSError, ValueError, KeyError, TypeError) as error:
        parser.error(str(error))


if __name__ == "__main__":
    main()
