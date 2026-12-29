"""Docker-only SSH transport for ess_cold_smoke. No cloud credentials."""
import hashlib
import json
from pathlib import Path
import shutil
import subprocess as sp
import os
import shlex

import bundle
import ess_stage
from p8_control import docker

IMAGE = "sbi-cold-ssh:lab"
SIZE = 625*1024*1024
PINS = {
    "k3s": "c2e5533967e3fbe983d9e0aa149e8eda652d86274d97d1804848f232ce8b5e04",
    "install.sh": "40b487f0d8ef4f5d1bf422e7bb6228cc7789c40ecc66c5ab067d396bbee9816e",
    "air.zst": "c5799a879b68adc996e9a09158d8ea7f04b46bff5241e9641c404809e687d29e",
}


def prepare(client, source, archive):
    staging = archive.parent/"stage"
    staging.mkdir()
    offline = staging/"offline"
    offline.mkdir()
    hashes = {}
    for name, expected in PINS.items():
        target = "k3s-airgap-images-arm64.tar.zst" if name=="air.zst" else name
        with (offline/target).open("xb") as out:
            if bundle.transfer(source/name,out) != expected:
                raise ValueError("incorrect release artifact "+name)
        hashes[target] = expected
    archive.rename(offline/"workloads.tar")
    hashes["workloads.tar"] = bundle.transfer(offline/"workloads.tar")
    raw = bundle.encode(dict(schema=1,arch="arm64",version="v1.34.5+k3s1",files=hashes))
    (offline/"manifest.json").write_bytes(raw)
    shutil.copyfile(bundle.__file__,staging/"bundle.py")
    padding = SIZE-sum(p.stat().st_size for p in staging.rglob("*") if p.is_file())
    if padding < 0:
        raise ValueError("payload exceeds 625 MiB")
    with (staging/"transport.bin").open("xb") as f:
        for pos in range(0,padding,1048576):
            f.write(os.urandom(min(padding-pos,1048576)))
    digest = hashlib.sha256(raw).hexdigest()
    pad_hash = bundle.transfer(staging/"transport.bin")
    docker("exec",client,"mkdir","-p","/stage")
    with sp.Popen(["tar","-C",str(staging),"-cf","-","."],env=dict(os.environ,COPYFILE_DISABLE="1"),
                  stdout=sp.PIPE) as src:
        docker("exec","-i",client,"tar","-xf","-","-C","/stage",stdin=src.stdout)
        if src.wait(10):
            raise RuntimeError("source staging failed")
    docker("exec",client,"test","-s","/stage/transport.bin")
    docker("exec",client,"ssh-keygen","-q","-t","ed25519","-N","","-f","/tmp/login")
    print(json.dumps(dict(payload=SIZE,padding=padding,digest=digest)),flush=True)
    return digest,pad_hash,docker("exec",client,"cat","/tmp/login.pub")


BOOT = """
ip route add default via "$1"
test ! -e /usr/local/bin/k3s && ! command -v k3s || exit 10
umask 077
mkdir -p /root/.ssh /var/lib/cloud/data
echo "$3" >/var/lib/cloud/data/instance-id
echo "restrict $4" >/root/.ssh/authorized_keys
ssh-keygen -q -t ed25519 -N '' -f /etc/ssh/ssh_host_ed25519_key
/usr/sbin/sshd -f /dev/null -h /etc/ssh/ssh_host_ed25519_key -o PermitRootLogin=prohibit-password -o AuthenticationMethods=publickey -o DisableForwarding=yes
until test -s /run/token; do sleep .05; done
umask 022
exec /usr/local/bin/k3s agent --node-name "$2" --server "https://$5:6443" --token-file /run/token
"""


def install(client,address,ident,key,token,anchor,manifest,fast,mark):
    digest,pad_hash,_ = manifest
    ssh = ["ssh","-F","/dev/null","-i","/tmp/login","-oBatchMode=yes","-oIdentitiesOnly=yes",
           "-oStrictHostKeyChecking=yes","-oUserKnownHostsFile=/tmp/hosts","-oGlobalKnownHostsFile=/dev/null",
           "-oConnectTimeout=5","-oCompression=no"]
    if fast:
        ssh += ess_stage.multiplex("/root/cm-"+ident)
    ssh += ["root@"+address]

    def execute(cmd, data=None):
        sp.run(["docker","exec","-i",client,"sh","-ec",cmd],input=data,
               stdin=sp.DEVNULL if data is None else None,check=True,timeout=150)
    def remote(cmd, data=None):
        execute(shlex.join(ssh+["set -eu; umask 077; "+cmd]),data)
    execute("cat >/tmp/hosts",(address+" "+key+"\n").encode())
    remote('test "$(cat /var/lib/cloud/data/instance-id)" = '+ident+'; test ! -e /opt/sbi; mkdir -p /opt/sbi')
    mark("ssh")
    receive = "set -eu; umask 077; tar -xf - -C /opt/sbi"
    execute("set -o pipefail; tar -cf - -C /stage . | "+shlex.join(ssh+[receive]))
    mark("transfer")
    remote("cd /opt/sbi; echo '"+pad_hash+"  transport.bin' | sha256sum -c --status; "
           "python3 -I -B bundle.py verify --bundle offline --digest "+digest)
    mark("checksum")
    images = "workloads.tar" if fast else "*.tar*"
    remote("cd /opt/sbi/offline; cp k3s /usr/local/bin/k3s; "
           "chmod 755 /usr/local/bin/k3s; /usr/local/bin/k3s --version | grep -F 'v1.34.5+k3s1'; "
           "mkdir -p /var/lib/rancher/k3s/agent/images; mv "+images+" /var/lib/rancher/k3s/agent/images/; "
           "INSTALL_K3S_SKIP_DOWNLOAD=true INSTALL_K3S_SKIP_START=true INSTALL_K3S_SKIP_ENABLE=true "
           "sh install.sh agent --server https://"+anchor+":6443 --token-file /run/token; test -s /etc/init.d/k3s-agent")
    mark("installed")
    remote("cat >/run/token.tmp; mv /run/token.tmp /run/token",token.encode())
