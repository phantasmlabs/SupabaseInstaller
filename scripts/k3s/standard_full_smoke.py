"""Verify a trusted complete release on isolated ARM64 Docker Desktop, without a cloud account."""
from contextlib import ExitStack
import hashlib
import json
from pathlib import Path
import subprocess
import sys
import tempfile
from types import SimpleNamespace

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
import p8_control as lab

CLIENT = 'sbi-cold-ssh:lab'
BOOT = """
umask 077
mkdir -p /root/.ssh /opt
echo "restrict $1" >/root/.ssh/authorized_keys
ssh-keygen -q -t ed25519 -N '' -f /etc/ssh/ssh_host_ed25519_key
exec /usr/sbin/sshd -De -f /dev/null -h /etc/ssh/ssh_host_ed25519_key -o PermitRootLogin=prohibit-password -o AuthenticationMethods=publickey -o DisableForwarding=yes
"""


def digest(path):
    h = hashlib.sha256()
    with path.open('rb') as f:
        for chunk in iter(lambda:f.read(1048576),b''):
            h.update(chunk)
    return h.hexdigest()


def run(archive):
    assert digest(archive)==Path(str(archive)+'.sha256').read_text().split()[0]
    with ExitStack() as stack:
        tmp=Path(stack.enter_context(tempfile.TemporaryDirectory(dir=archive.parent)))
        root=tmp/'sbi'
        root.mkdir()
        subprocess.run(['tar','-xf',str(archive),'-C',str(root)],check=True)
        for line in (root/'SHA256SUMS').read_text().splitlines():
            expected, name=line.split(maxsplit=1)
            assert digest(root/name)==expected
        sys.path.insert(0,str(root/'scripts/k3s'))
        import standard_install, project_node_guard, project_starter, standard_binding
        import standard_deploy_smoke as smoke
        assert standard_install.__file__.startswith(str(root))
        print('release verified; using packaged installer, Console, Manager and UI',flush=True)
        # Build once before starting etcd. In Docker Desktop the transport,
        # destination and all three database volumes otherwise share one disk.
        import worker_bundle, ssh_deploy
        payloads=tmp/'payloads'
        payloads.mkdir()
        for role in ('mixed','witness'):
            directory,checksum=worker_bundle.prepare(root/'offline-amd64',(root/'digest').read_text().strip(),
                                                     tmp/'cache',role=role)
            file=ssh_deploy.package(SimpleNamespace(state=payloads, bundle=directory, digest=checksum,
                                    arch='amd64',worker=True,role=role))
            (payloads/(role+'.sha256')).write_text(digest(file))
            file.rename(payloads/(role+'.tar'))
            print('verified release role payload prepared',role,flush=True)
        ssh_hosts={}
        def start(stack,call,args,record,guard,join,evolve,entry):
            net=args.database_node.removesuffix('-db')
            targets={}
            transports={}
            for role,node in zip(('mixed','witness'),args.replica_node):
                key=tmp/role
                subprocess.run(['ssh-keygen','-q','-t','ed25519','-N','','-f',str(key)],check=True)
                cid=lab.docker('run','--pull=never','-d','--network',net,'--hostname',node,
                               '--entrypoint','sh',CLIENT,'-ec',BOOT,'boot',key.with_suffix('.pub').read_text().strip())
                stack.callback(lab.docker,'rm','-fv',cid)
                transports[role]=cid
                ip=lab.docker('inspect','-f','{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}',cid)
                lab.wait(lambda:lab.docker('exec',cid,'test','-s','/etc/ssh/ssh_host_ed25519_key.pub')=='',10)
                fp=lab.docker('exec',cid,'ssh-keygen','-lf','/etc/ssh/ssh_host_ed25519_key.pub').split()[1]
                ssh_hosts[node]=ip
                targets[role]=dict(host=ip,name=node,fingerprint=fp,key=key.read_text())
            inputs={}
            for ref in ['secret/shop-storage-keys',*['service/shop-'+r for r in smoke.standard_gateway.ROUTES]]:
                inputs[ref]=json.loads(call('get',ref,'-o','json'))
            cid=lab.docker('run','-d','--pull=never','--network',net,'--entrypoint','sh',
                           '-v',str(root)+':/opt/sbi:ro','-v',str(payloads)+':/payloads:ro',CLIENT,'-c','sleep 2400')
            stack.callback(lab.docker,'rm','-fv',cid)
            lab.docker('cp',str(HERE/'standard_full_client.py'),cid+':/client.py')
            proc=subprocess.Popen(['docker','exec','-i',cid,'python3','-IBu','/client.py'],
                                  stdin=subprocess.PIPE,stdout=subprocess.PIPE,text=True)
            def send(value):
                proc.stdin.write(json.dumps(value)+'\n')
                proc.stdin.flush()
            try:
                clean={k:record[k] for k in ('installed','name','namespace','operation','identity')}
                send(dict(record=clean,inputs=inputs,targets=targets))
                for line in proc.stdout:
                    msg=json.loads(line)
                    action=msg.pop('action')
                    if action=='launch':
                        print('SSH authenticated and payload verified',msg['role'],flush=True)
                        # End the SSH bootstrap environment and let the native
                        # ARM64 K3s container take over the exact private IP.
                        lab.docker('network','disconnect',net,transports[msg['role']])
                        reply=join(msg['role'])
                    elif action=='starterStart':
                        reply=evolve(msg['uid'])
                    elif action=='entryDeploy':
                        reply=entry(msg['uid'])
                    else:
                        assert action in ('starterStatus','inventory','placementCheck')
                        reply=guard(action,**msg)
                    send(reply)
                assert proc.wait(timeout=15)==0, 'Manager HTTP workflow failed'
            finally:
                proc.stdin.close()
                if proc.poll() is None:
                    proc.terminate()
                    proc.wait(timeout=10)
        def drill(*a):
            with ExitStack() as hosts:
                smoke.drill(*a,manager=lambda *x: start(hosts,*x))
        smoke.v3_smoke.run(drill,evolving=True,starter=True,mixed_mib=4096,witness_mib=2048,
                           version=lab.NEW,install_single=smoke.install_single,ssh_hosts=ssh_hosts)
        print('complete release Docker drill passed',flush=True)


if __name__=='__main__':
    run(Path(sys.argv[1]).resolve())
