"""Exercise offline K3s agent import on a bounded Docker tmpfs. ARM64 lab only."""
import json
from contextlib import ExitStack
from pathlib import Path
import secrets
import subprocess as sp
import sys
import time

sys.path.insert(0,str(Path(__file__).resolve().parent))
from p8_control import docker, wait, runtime_ready
import bundle
from ess_cold_ssh import PINS
import worker_bundle

BOOT = """
set -eu
ip route add default via "$1"
mkdir -p /var/lib/rancher/opt/sbi/offline /var/lib/rancher/state/tmp /var/lib/rancher/k3s/agent/images /var/lib/rancher/bin

cp /input/* /var/lib/rancher/opt/sbi/offline/
cp -r /var/lib/rancher/opt/sbi/offline /var/lib/rancher/state/tmp/bundle
cd /var/lib/rancher/state/tmp/bundle
install -m755 k3s /var/lib/rancher/bin/k3s
mv *.tar* /var/lib/rancher/k3s/agent/images/
echo staged >/run/staged
while ! test -s /run/token;do sleep .1;done
exec /var/lib/rancher/bin/k3s agent --node-name "$2" --server "https://$3:6443" --token-file /run/token --data-dir /var/lib/rancher/k3s
"""
CLEAN = """
source /code/bootstrap.sh
ess_root=/var/lib/rancher/opt/sbi
bundle=$ess_root/offline
state=/var/lib/rancher/state
data=/var/lib/rancher/k3s
binary=/var/lib/rancher/bin/k3s
archive=k3s-airgap-images-arm64.tar.zst
script_dir=/code
tmp=$state/tmp
digest=$(sha256sum "$bundle/manifest.json"|cut -d' ' -f1)
echo "$digest" > "$ess_root/.ssh-release"
touch "$state/ready"
cleanup_worker
echo after-cleanup
df -k /var/lib/rancher | tail -1
"""

def run(directory, limits):
    assert bundle.transfer(directory/'k3s') == PINS['k3s']
    assert bundle.transfer(directory/'k3s-airgap-images-arm64.tar.zst') == PINS['air.zst']
    assert bundle.check_workloads(directory/'workloads.tar','arm64') == worker_bundle.TAGS
    prefix='slim-'+secrets.token_hex(4)
    with ExitStack() as stack:
        net=docker('network','create','--internal',prefix)
        stack.callback(docker,'network','rm',net)
        gateway=docker('network','inspect','-f','{{(index .IPAM.Config 0).Gateway}}',net)
        def start(owner,name,*args):
            cid=docker('run','--pull=never','-d','--network',net,'--privileged','--tmpfs','/run','--hostname',name,*args)
            owner.callback(docker,'rm','-fv',cid)
            return cid
        server=start(stack,prefix,'--tmpfs','/var/run','--entrypoint','/bin/sh','rancher/k3s:v1.34.5-k3s1',
                     '-ec','ip route add default via "$1"; exec k3s server --cluster-init --disable=traefik,servicelb,metrics-server,local-storage,coredns --disable-network-policy','boot',gateway)
        wait(lambda:runtime_ready(server))
        def kub(*args):
            return docker('exec',server,'kubectl','--request-timeout=4s',*args)
        wait(lambda:kub('get','--raw=/readyz')=='ok')
        token=docker('exec',server,'cat','/var/lib/rancher/k3s/server/agent-token')
        anchor=docker('inspect','-f','{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}',server)
        for mb in limits:
            with ExitStack() as worker:
                name=prefix+'-'+str(mb)
                cid=start(worker,name,'--tmpfs',f'/var/lib/rancher:exec,size={mb}m','-v',str(directory)+':/input:ro',
                          '-v',str(Path(__file__).resolve().parent)+':/code:ro','sbi-cold-ssh:lab','-ec',BOOT,'boot',gateway,name,anchor)
                def execute(*args):
                    return docker('exec',cid,*args)
                print('limit MiB',mb,flush=True)
                try:
                    wait(lambda:execute('test','-s','/run/staged')=='',45)
                    print('staged',execute('df','-k','/var/lib/rancher').splitlines()[-1],flush=True)
                    sp.run(['docker','exec','-i',cid,'sh','-ec','umask 077; cat >/run/key; mv /run/key /run/token'],input=token.encode(),check=True)
                    wait(lambda:runtime_ready(cid),45)
                    docker('exec','-d',cid,'sh','-c','while true; do df -k /var/lib/rancher | tail -1 >>/run/usage; sleep .2;done')
                    def ready():
                        state=json.loads(kub('get','node',name,'-o','json'))['status']['conditions']
                        tags=execute('/var/lib/rancher/bin/k3s','ctr','--namespace','k8s.io','images','ls','-q').splitlines()
                        return any(c['type']=='Ready' and c['status']=='True' for c in state) and all('docker.io/'+tag in tags for tag in worker_bundle.TAGS)
                    wait(ready,45)
                    for image in sorted(worker_bundle.TAGS):
                        print(execute('/var/lib/rancher/bin/k3s','ctr','-n','k8s.io','run','--net-host','--rm','docker.io/'+image,'check','postgrest' if 'postgrest' in image else 'edge-runtime','--version'),flush=True)
                    print(execute('sh','-c',"""du -sm /var/lib/rancher/k3s/agent/containerd/* |sort -rn|head -4;sort -k3nr /run/usage|head -1"""),flush=True)
                    assert ready()
                    print('Ready + both images',execute('df','-k','/var/lib/rancher').splitlines()[-1],flush=True)
                    print(execute('bash','-ec',CLEAN),flush=True)
                    print(execute('sh','-c','sort -k3nr /run/usage|head -1'),flush=True)
                except Exception as e:
                    print(type(e).__name__,getattr(e,'stderr',b'')[-220:],flush=True)
                    logs=sp.run(['docker','logs',cid],stdout=sp.PIPE,stderr=sp.STDOUT).stdout
                    logs += getattr(e,'stderr',b'')
                    print('disk full',b'no space left' in logs,flush=True)
                    if b'no space left' not in logs:
                        print([x[:200] for x in logs.decode(errors='ignore').splitlines() if 'error' in x.lower() and 'token' not in x.lower()][-3:],flush=True)
                        raise

if __name__=='__main__':
    run(Path(sys.argv[1]).resolve(),list(map(int,sys.argv[2:])))
