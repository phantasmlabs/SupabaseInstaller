"""Offline grant durability drill. Never target an existing DCS or project."""
import os
from pathlib import Path
import secrets
import signal
import subprocess
import sys
import tempfile

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
from fixture import DCS, Docker, dependencies, inputs
from scenarios import Lab, topology, wait, require
from dcs_tls import DCSTLS, raft


def main():
    os.umask(0o077)
    pg, etcd = inputs(dependencies(Path(sys.argv[1])))
    d = Docker("sbi-ha-" + secrets.token_hex(16))
    d.verify()
    lab = Lab(d, pg, etcd, policy="strict_sync")
    lab._manifest = topology(d.name, "strict_sync", dcs_tls=True)
    lab.dcs_tls = DCSTLS(d.name)
    files = lab.dcs_tls.files("probe")
    with tempfile.TemporaryDirectory() as tmp:
        binary = Path(tmp) / "grant-test"
        subprocess.run(["go","test","-c","-tags","grantlab","-o",str(binary),"./apps/manager/internal/socialstate"],
                       cwd=HERE.parents[1], env={**os.environ,"GOOS":"linux","GOARCH":"arm64","CGO_ENABLED":"0"},check=True)
        files["tmp/grant-test"] = binary.read_bytes()

    def check(phase):
        result = d.run("probe","sh","-c",'PHASE="$1" /tmp/grant-test -test.run "^TestGrantCluster$" || echo FAILED',
                       "sh",phase,timeout=35)
        require(result == "PASS",phase+" "+result[:400])
        print(phase,"passed",flush=True)

    signal.signal(signal.SIGTERM,lambda *_:sys.exit(1))
    try:
        d.network()
        d.create("probe","chmod 700 /tmp/grant-test; exec sleep 600",files,memory=160)
        lab.start_dcs()
        check("issue")
        cluster, old, term, _ = wait("initial leader",lambda:raft(lab,DCS))
        pair = tuple(n for n in DCS if n!=old)
        d.act("kill",old)
        current,new,following,_=wait("replacement leader",lambda:raft(lab,pair))
        require(current==cluster and following>term and new!=old,"failed election")
        check("take")
        d.act("kill",new)
        check("lost")
        d.act("start",old,new)
        wait("all voters",lambda:lab.majority(3) and raft(lab,DCS))
        check("recover")
    finally:
        d.cleanup()


if __name__=="__main__":
    main()
