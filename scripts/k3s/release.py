"""Compatibility helpers for the existing social login adapter."""
from pathlib import Path

import subprocess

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
