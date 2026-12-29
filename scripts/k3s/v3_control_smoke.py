"""Opt-in smoke on a disposable K3s source and a fresh networkless recovery node."""
import base64
import json
import os
from pathlib import Path
import secrets
import subprocess
import sys
import tempfile

import checkpoint
import v3_control as dr


def smoke(source, manager):
    os.umask(0o077)
    prefix = ["docker", "exec", source]
    def remote(*args, **kw):
        return dr.run(prefix + list(args), **kw)

    ns = "dr-" + secrets.token_hex(5)
    owner = secrets.token_hex(16)
    remote("kubectl", "create", "namespace", ns)
    obj = dict(apiVersion="v1", kind="Secret", immutable=True, stringData=dict(test=secrets.token_hex(32)),
               metadata=dict(name="test-pg-keys", namespace=ns,
                             annotations={"supabase-manager.io/elastic-install":owner}))
    subprocess.run(["docker", "exec", "-i", source, "kubectl", "create", "-f", "-"],
                   input=json.dumps(obj).encode(), check=True)
    def uid(ref):
        return json.loads(remote("kubectl", "-n", ns, "get", ref, "-o", "json"))["metadata"]["uid"]

    node = dict(name="drsource", uid=uid("node/drsource"))
    record = dict(name="test", namespace=ns, operation=owner, installed=True, keysUID=uid("secret/test-pg-keys"),
                  identity=dict(cluster=uid("namespace/kube-system"), namespaceUID=uid("namespace/"+ns),
                                db=node, app=node, single=True))
    with tempfile.TemporaryDirectory() as tmp:
        root = Path(tmp).resolve()
        for name in ("repo", "scratch", "state"):
            (root / name).mkdir()
        (root / "state/checkpoint.json").write_bytes(checkpoint._record(record))
        cfg = dict(manager=manager, repo=str(root / "repo"), scratch=str(root / "scratch"),
                   state=str(root / "state"), retentionDays=7, minFreeBytes=1024**2,
                   image=dr.run(["docker","inspect","-f","{{.Image}}",source]).decode().strip())
        for part in dr.PARTS:
            path = root / part
            path.write_bytes(base64.b64encode(secrets.token_bytes(32)))
            cfg[part + "Key"] = str(path)
        cfg["pins"] = dr.inspect(remote, record)[0]
        config = root / "config"
        config.write_text(json.dumps(cfg))
        args = ["--config", str(config)]
        dr.require(dr.main(["backup", *args], remote) == 0, "backup failed")
        dr.require(dr.main(["status", *args]) == 0, "status failed")
        point, = (root / "repo").glob("[0-9]*")
        args.extend(["--point", point.name])
        dr.require(dr.main(["restore", *args]) == 0, "restore failed")
        with (point / "token").open("ab") as out:
            out.write(b"!")
        dr.require(dr.main(["verify", *args]) == 1, "damaged escrow accepted")
        cfg["pins"]["token"] = "0"*64
        config.write_text(json.dumps(cfg))
        dr.require(dr.main(["backup", *args[:2]], remote) == 1, "wrong token pin accepted")
        dr.require(not list((root / "scratch").iterdir()), "staging leak")
        print("PASS: isolated restore; damaged escrow and conflicting token rejected; staging empty")


if __name__ == "__main__":
    smoke(*sys.argv[1:])
