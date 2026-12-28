"""Compatibility helpers for the existing social login adapter."""
HOST = "kubernetes.io/hostname"

CONTROL = ("node-role.kubernetes.io/control-plane", "node-role.kubernetes.io/master")

def _ready(resource):
    return [c["status"] for c in resource.get("status", {}).get("conditions", [])
            if c["type"] == "Ready"] == ["True"]
