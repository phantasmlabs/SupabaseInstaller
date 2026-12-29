"""The project server and each socket-activated guard must speak the same protocol."""
import hashlib
import os
from pathlib import Path


MODULES = ("project_control", "project_servers", "project_node_guard", "project_lifecycle",
           "project_services", "project_runtime", "envoy_release", "realtime_pair")
FEATURES = ("lifecycle", "releases", "realtime", "envoy")


def descriptor(directory):
    # A normal deployment has no upgrade manifest. Bind the protocol to the
    # actual modules in both layouts, plus the exact release for upgrade kits.
    value = hashlib.sha256()
    files = [directory/(name+".py") for name in MODULES]
    manifest = directory.parent.parent/"SHA256SUMS"
    if manifest.exists():
        files.append(manifest)
    for path in files:
        if path.resolve(strict=True)!=path or not path.is_file():
            raise ValueError("Untrusted project control module")
        value.update(path.name.encode()+b"\0"+hashlib.sha256(path.read_bytes()).digest())
    return dict(protocol=1,release=value.hexdigest(),features=list(FEATURES))


def local():
    actual = descriptor(Path(__file__).resolve().parent)
    if os.environ.get("SBI_PROJECT_CONTROL",actual["release"])!=actual["release"]:
        raise ValueError("Project control release changed")
    return actual


def match(value, expected):
    if not isinstance(value,dict) or type(value.get("protocol")) is not int or value!=expected:
        raise ValueError("Project server and node guard disagree")
