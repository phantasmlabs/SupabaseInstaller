"""Opt-in single-server Docker check. No cloud configuration or host kubeconfig."""
import json
import os
from pathlib import Path
import secrets
import subprocess
import sys
import tempfile

sys.path.insert(0, str(Path(__file__).resolve().parent))
from p8_control import NEW, docker, runtime_ready, wait


def main():
    name = "sbi-compute-" + secrets.token_hex(5)
    network = docker("network", "create", "--internal", name)
    cid = None
    try:
        gateway = docker("network", "inspect", "-f", "{{(index .IPAM.Config 0).Gateway}}", network)
        cid = docker("run", "-d", "--pull=never", "--network", network, "--name", name,
                     "--privileged", "--tmpfs", "/run", "--tmpfs", "/var/run",
                     "--entrypoint", "/bin/sh", "rancher/k3s:" + NEW, "-ec",
                     'ip route add default via "$1"; exec /bin/k3s server --cluster-init '
                     '--disable=traefik,servicelb,metrics-server,local-storage,coredns '
                     '--disable-network-policy --node-name "$2"', "boot", gateway, name)
        wait(lambda: runtime_ready(cid))
        wait(lambda: docker("exec", cid, "kubectl", "get", "--raw=/readyz") == "ok")
        wait(lambda: docker("exec", cid, "kubectl", "get", "node", name, "-o",
                            "jsonpath={.status.conditions[?(@.type=='Ready')].status}") == "True")
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            shim = root / "kubectl"
            shim.write_text('#!/bin/sh\nset -eu\ntest "$1" = --kubeconfig && test "$2" = /smoke || exit 2\n'
                            'shift 2\nexec docker exec -i ' + cid + ' kubectl "$@"\n')
            shim.chmod(0o700)
            env = dict(os.environ, PATH=tmp + os.pathsep + os.environ["PATH"])
            policy, state = root / "policy", root / "state"

            def run(action):
                cmd = [str(Path(__file__).resolve().parents[1] / "install-supabase-node.sh"),
                       "k3s", "compute", action, "--namespace", "default", "--name", "shop",
                       "--kubeconfig", "/smoke", "--state", str(state), "--policy", str(policy)]
                return json.loads(subprocess.check_output(cmd, env=env, timeout=90))

            # Ready can precede removal of the node initialization taint.
            wait(lambda: run("inspect")["nodes"][0]["schedulable"])
            cfg = run("initial-policy")
            if cfg["anchor"]["name"] != name or "ecs" in cfg or cfg["workers"]:
                raise RuntimeError("unexpected generated policy")
            policy.write_text(json.dumps(cfg))
            if run("plan")["action"] != "hold" or state.exists():
                raise RuntimeError("plan should hold with no workload and leave no state")
            if not run("pause")["paused"] or run("tick")["action"] != "paused":
                raise RuntimeError("pause not respected")
            if run("resume")["paused"] or run("tick")["action"] != "hold":
                raise RuntimeError("unexpected action after resume")
            if [e["action"] for e in run("status")["events"]] != ["paused", "resumed"]:
                raise RuntimeError("missing audit events")
    finally:
        if cid:
            docker("rm", "-f", "-v", cid)
        docker("network", "rm", network)
    print("Single-server policy, plan, pause, resume and audit passed. No ECS actions.")


if __name__ == "__main__":
    main()
