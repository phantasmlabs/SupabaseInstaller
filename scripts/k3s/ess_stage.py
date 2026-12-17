"""Send only the offline runtime and installer, over authenticated SSH."""
import argparse
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path
import re
import subprocess

import bundle
from ecs import require

ROOT = Path("/opt/sbi")
FILES = ("scripts/install-supabase-node.sh", "scripts/k3s/bootstrap.sh",
         "scripts/k3s/bundle.py", "scripts/k3s/ess-worker-hostname.sh")


def verify(digest, root=ROOT):
    bundle.verify(argparse.Namespace(arch="amd64", bundle=root / "offline", digest=digest))
    for name in FILES + ("offline/workloads.tar",):
        path = (root if name.startswith("offline/") else ROOT) / name
        require(path.resolve(strict=True) == path and path.is_file() and
                path.stat().st_uid == 0 and not path.stat().st_mode & 0o022,
                "missing or untrusted ESS staging file " + name)


def multiplex(path):
    """Use a private, single-join socket. Never share between instance identities."""
    return ["-oControlMaster=auto", "-oControlPersist=20", "-oControlPath="+str(path)]


def stage(ssh, instance, digest, root=ROOT):
    require(re.fullmatch(r"i-[a-z0-9]{1,62}", instance) and re.fullmatch("[0-9a-f]{64}", digest),
            "invalid ESS staging identity")
    # Never unpack over an existing install. Completed transfers are reusable
    # after an interrupted join only on this same instance and bundle.
    guard = ('set -eu; umask 077; cloud-init status --wait >/dev/null; '
             'test "$(cat /var/lib/cloud/data/instance-id)" = ' + instance + '; ')
    check = ('test "$(cat /opt/sbi/.ess-stage)" = ' + instance + '-' + digest +
             '; bash /opt/sbi/scripts/k3s/ess-worker-hostname.sh')
    # Overlap the read-only boot probe with hashing. No payload leaves A
    # until both checks have succeeded.
    with ThreadPoolExecutor(max_workers=1) as background:
        local = background.submit(verify, digest, root)
        result = subprocess.run(ssh + [guard + 'if test -e /opt/sbi; then ' + check +
                                 '; else echo fresh; fi'], stdin=subprocess.DEVNULL,
                                capture_output=True, timeout=180, check=True)
        local.result()
    if not result.stdout:
        return
    require(result.stdout == b"fresh\n", "unexpected ESS worker response")
    receive = guard + (
        'test ! -e /opt/sbi; test ! -e /var/lib/rancher/k3s; test ! -e /etc/rancher/k3s; '
        'tmp=$(mktemp -d /opt/.ess.XXXXXXXX); trap \'rm -rf -- "$tmp"\' EXIT; '
        'tar -xf - -C "$tmp"; python3 -I -B "$tmp/scripts/k3s/bundle.py" verify '
        '--bundle "$tmp/offline" --digest ' + digest + '; '
        'echo ' + instance + '-' + digest + ' > "$tmp/.ess-stage"; '
        'mv -T "$tmp" /opt/sbi; trap - EXIT; ' + check)
    with subprocess.Popen(["tar", "-C", str(ROOT), "-cf", "-", *FILES, "-C", str(root), "offline"],
                          stdout=subprocess.PIPE) as src:
        try:
            subprocess.run(ssh + [receive], stdin=src.stdout, stdout=subprocess.DEVNULL,
                           stderr=subprocess.DEVNULL, timeout=600, check=True)
            require(src.wait(timeout=15) == 0, "incomplete ESS worker transfer")
        finally:
            if src.poll() is None:
                src.kill()
