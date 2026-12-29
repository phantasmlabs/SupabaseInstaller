"""Isolated Docker K3s cold worker. No ECS API, public ports or host kubeconfig."""
import argparse
import base64
from contextlib import ExitStack
import hashlib
import json
from pathlib import Path
import secrets
import socket
import subprocess as sp
import sys
import tempfile
import threading
import time
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parent))
import compute_nodes as nodes
import ess
import ess_identity as identity
import ess_cold_ssh as transport
from workloads import REST_IMAGE
from p8_control import docker, runtime_ready, OLD, BOX

PYTHON = "sbi-ecs:patroni"
K3S = "rancher/k3s:" + OLD
# The simulated metadata endpoint never receives the signing key.
RESPONDER = """
import http.server, sys, threading, re, os
sys.path.insert(0,'/tmp')
import worker
class Metadata(http.server.BaseHTTPRequestHandler):
    def log_message(self,*args): pass
    def answer(self, value):
        self.send_response(200)
        self.end_headers()
        self.wfile.write(value.encode())
    def do_PUT(self):
        assert self.path == '/api/token'
        self.answer('local-only')
    def do_GET(self):
        assert self.headers['X-aliyun-ecs-metadata-token']=='local-only'
        if self.path.endswith('/document'):
            return self.answer(sys.argv[1])
        audience=self.path.split('?audience=')[-1]
        assert re.fullmatch('[a-f0-9]{64}',audience)
        print(audience,flush=True)
        self.answer(input())
server=http.server.HTTPServer(('127.0.0.1',0),Metadata)
worker.ROOT='http://127.0.0.1:%d/' % server.server_port
threading.Thread(target=server.serve_forever,daemon=True).start()
print('ready',flush=True)
worker.serve()
"""
RELAY = """
import socket,sys,time
for _ in range(30):
    try:
        s=socket.create_connection((sys.argv[1],19443),timeout=3)
        break
    except ConnectionRefusedError:
        time.sleep(.05)
with s:
    s.sendall(sys.stdin.buffer.readline(34))
    sys.stdout.buffer.write(s.makefile('rb').readline(32769))
"""


def until(check, timeout=100):
    end = time.monotonic()+timeout
    while time.monotonic() < end:
        try:
            if check():
                return
        except sp.CalledProcessError:
            pass
        time.sleep(.25)
    raise RuntimeError("timeout waiting for "+str(check))


def ip(cid):
    return docker("inspect","-f","{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}",cid)


def sign_once(proc, doc, cert, secret):
    audience = proc.stdout.readline().decode().strip()
    if len(audience) != 64 or not all(c in "abcdef0123456789" for c in audience):
        raise RuntimeError("missing signed challenge")
    content = doc[:-1]+',"audience":"'+audience+'"}'
    sig = sp.check_output(["openssl","smime","-sign","-binary","-signer",str(cert),
                           "-inkey",str(secret),"-outform","DER"],input=content.encode(),timeout=5)
    proc.stdin.write(base64.b64encode(sig)+b"\n")
    proc.stdin.flush()


def stop(proc):
    if proc.poll() is None:
        proc.terminate()
    try:
        proc.wait(3)
    except sp.TimeoutExpired:
        proc.kill()
        proc.wait()


def authenticate(stack, root, client, responder, anchor, address, ident, cert, secret, mark):
    doc = json.dumps({"instance-id":ident,"private-ipv4":address,"region-id":"lab",
                      "owner-account-id":"123"}, separators=(",",":"))
    pub = root/"host.pub"
    if not pub.exists():
        sp.run(["ssh-keygen","-q","-t","ed25519","-N","","-f",str(root/"host")],check=True)
    source = Path(__file__).with_name("ess_identity_worker.py").read_text()
    (root/"worker.py").write_text(source.replace("@ANCHOR@",anchor))
    docker("exec",responder,"mkdir","-p","/etc/ssh")
    if (root/"host").exists():
        docker("cp",str(pub),responder+":/etc/ssh/ssh_host_ed25519_key.pub")
    docker("cp",str(root/"worker.py"),responder+":/tmp/worker.py")
    proc = sp.Popen(["docker","exec","-i",responder,"python3","-I","-B","-c",RESPONDER,doc],
                    stdin=sp.PIPE, stdout=sp.PIPE)
    stack.callback(stop,proc)
    import select
    if not select.select([proc.stdout],[],[],10)[0] or proc.stdout.readline()!=b"ready\n":
        raise RuntimeError("worker responder failed")
    mark("responder")
    signer = threading.Thread(target=sign_once,args=(proc,doc,cert,secret),daemon=True)
    signer.start()

    def connect(endpoint,timeout):
        if endpoint != (address,identity.PORT):
            raise RuntimeError("wrong worker")
        local, peer = socket.socketpair()
        with peer:
            relay = sp.Popen(["docker","exec","-i",client,"python3","-I","-c",RELAY,address],
                             stdin=peer,stdout=peer)
            stack.callback(stop,relay)
        return local

    der = sp.check_output(["openssl","x509","-in",str(cert),"-outform","DER"])
    with patch.object(identity,"CERT",cert), patch.object(identity,"CERT_HASH",hashlib.sha256(der).hexdigest()), \
         patch.object(identity.socket,"create_connection",side_effect=connect):
        def forbidden(*args):
            raise AssertionError("cloud API or console access forbidden")
        cloud = ess.ESS(dict(profile="offline", region="lab", zone="lab-a", vSwitchId="vsw-local",
                             securityGroupId="sg-local", imageId="ubuntu_26_04_x64_20G_alibase_20261126.vhd",
                             instanceType="ecs.g7.large", keyPairName="lab-key", systemDiskGiB=40,
                             maxHourlyCents=1, currency="CNY"), "lab",
                        dict(groupId="asg-local",configurationId="asc-local",
                             ruleAri="ari:acs:ess:lab:123:scalingrule/asr-test"), forbidden)
        cloud.identity_anchor = anchor
        key = cloud.worker_key(ident,address)
    signer.join(2)
    if signer.is_alive() or key != " ".join(pub.read_text().split()[:2]):
        raise RuntimeError("worker key mismatch")
    mark("verified")
    return key


def run(rounds, rest, assets=None, compare=False, ram=False):
    prefix = "sbi-cold-"+secrets.token_hex(5)
    with ExitStack() as outer:
        root = Path(outer.enter_context(tempfile.TemporaryDirectory()))
        cert,secret = root/"cert.pem",root/"key.pem"
        sp.run(["openssl","req","-x509","-newkey","rsa:2048","-nodes","-subj","/CN=local",
                "-keyout",str(secret),"-out",str(cert)],check=True,capture_output=True)
        archive = root/"workloads.tar"
        docker("save","-o",str(archive),REST_IMAGE if rest else BOX,"rancher/mirrored-pause:3.6")
        net = docker("network","create","--internal",prefix)
        outer.callback(docker,"network","rm",net)
        gateway = docker("network","inspect","-f","{{(index .IPAM.Config 0).Gateway}}",net)

        def start(stack, name, *args):
            cid = docker("run","-d","--pull=never","--name",name,*args)
            stack.callback(docker,"rm","-fv",cid)
            return cid

        def k3s(stack,name,cmd):
            return start(stack,name,"--network",net,"--privileged","--tmpfs","/run","--tmpfs","/var/run",
                         "--hostname",name,"--entrypoint","/bin/sh",K3S,"-ec",
                         'ip route add default via "$1"; '+cmd,"boot",gateway,name)

        def helper(stack,name,node):
            return start(stack,name,"--network","container:"+node,"--entrypoint","sleep",PYTHON,"600")

        server = k3s(outer,prefix,'exec k3s server --cluster-init --node-name "$2" '
                     '--disable=traefik,servicelb,metrics-server,local-storage,coredns --disable-network-policy')
        def kub(*args):
            return docker("exec",server,"kubectl","--request-timeout=5s",*args,timeout=10)
        until(lambda: runtime_ready(server))
        until(lambda: kub("get","--raw=/readyz")=="ok")
        until(lambda: any(n["schedulable"] for n in nodes.discover(kub)))
        anchor = ip(server)
        client = helper(outer,prefix+"-client",server) if not assets else start(
            outer,prefix+"-client","--network","container:"+server,*(["--tmpfs","/stage:size=750m"] if ram else []),"--entrypoint","sleep",transport.IMAGE,"1800")
        archive_size = archive.stat().st_size
        if assets:
            manifest = transport.prepare(client,assets,archive)
        token = docker("exec",server,"cat","/var/lib/rancher/k3s/server/agent-token")
        if rest:
            password = secrets.token_hex(24)
            db = start(outer,prefix+"-db","--network",net,"-e","POSTGRES_PASSWORD="+secrets.token_hex(24),"postgres:16")
            until(lambda: docker("exec",db,"pg_isready","-h","127.0.0.1").endswith("accepting connections"))
            def sql(statement):
                sp.run(["docker","exec","-i",db,"psql","-U","postgres","-v","ON_ERROR_STOP=1"],
                       input=statement.encode(),check=True,timeout=10,stdout=sp.DEVNULL)
            sql("CREATE ROLE reader; CREATE ROLE api LOGIN NOINHERIT PASSWORD '"+password+"'; "
                "GRANT reader TO api; CREATE TABLE probe(id text); GRANT SELECT ON probe TO reader;")
            dburi = "postgres://api:"+password+"@"+ip(db)+":5432/postgres"
        for i in range(rounds):
            ident = "i-"+secrets.token_hex(8)
            name = ess.ESS.node_name(ident)
            service = "probe-"+str(i)
            folder = root/service
            folder.mkdir()
            if rest:
                sql("TRUNCATE probe; INSERT INTO probe VALUES ('"+ident+"');")
            times = {}
            def mark(stage):
                times[stage] = round(time.monotonic()-start_time,3)
                print(stage,times[stage],flush=True)
            with ExitStack() as stack:
                start_time = time.monotonic()
                fast = bool(assets and (not compare or i%4 in (1,2)))
                if assets:
                    worker = start(stack,name,"--network",net,"--privileged","--tmpfs","/run",
                                   "--tmpfs","/var/run",*(["--tmpfs","/opt:exec,size=750m","--tmpfs",
                                     "/var/lib/rancher/k3s:exec,size=2500m"] if ram else ["-v","/var/lib/rancher/k3s"]),
                                   "--hostname",name,"--entrypoint","sh",transport.IMAGE,
                                   "-ec",transport.BOOT,"boot",gateway,name,ident,manifest[2],anchor)
                    address = ip(worker)
                    until(lambda: docker("exec",worker,"test","-s","/etc/ssh/ssh_host_ed25519_key.pub")=="",10)
                    docker("cp",worker+":/etc/ssh/ssh_host_ed25519_key.pub",str(folder/"host.pub"))
                    mark("boot")
                    key = authenticate(stack,folder,client,worker,anchor,address,ident,cert,secret,mark)
                    transport.install(client,address,ident,key,token,anchor,manifest,fast,mark)
                else:
                    worker = k3s(stack,name,'until test -s /run/token; do sleep 0.1; done; '
                                 'exec k3s agent --node-name "$2" --server https://'+anchor+':6443 --token-file /run/token')
                    address = ip(worker)
                    mark("boot")
                    responder = helper(stack,name+"-id",worker)
                    authenticate(stack,folder,client,responder,anchor,address,ident,cert,secret,mark)
                    docker("exec",worker,"mkdir","-p","/var/lib/rancher/k3s/agent/images")
                    docker("cp",str(archive),worker+":/var/lib/rancher/k3s/agent/images/workloads.tar")
                    mark("images")
                    sp.run(["docker","exec","-i",worker,"sh","-ec","umask 077; cat >/run/key; mv /run/key /run/token"],
                           input=token.encode(),check=True,timeout=10)
                mark("agent")
                until(lambda: runtime_ready(worker))
                mark("containerd")
                def joined():
                    return any(n["name"]==name and n["schedulable"] for n in nodes.discover(kub))
                until(joined)
                nodes.verify(kub,name,address)
                mark("joined")
                pod = dict(apiVersion="v1",kind="Pod",metadata=dict(name=service,labels=dict(app=service)),
                           spec=dict(nodeSelector={"kubernetes.io/hostname":name},
                            containers=[dict(name="http",image=BOX,imagePullPolicy="Never",
                                command=["sh","-ec","mkdir /www; echo "+ident+" >/www/index.html; exec httpd -f -p 8080 -h /www"],
                                readinessProbe=dict(httpGet=dict(path="/",port=8080),periodSeconds=1))]))
                if rest:
                    pod["spec"]["containers"] = [dict(name="rest",image=REST_IMAGE,imagePullPolicy="Never",
                        env=[dict(name="PGRST_DB_URI",value=dburi),dict(name="PGRST_DB_ANON_ROLE",value="reader")],
                        readinessProbe=dict(httpGet=dict(path="/probe",port=3000),periodSeconds=1))]
                svc = dict(apiVersion="v1",kind="Service",metadata=dict(name=service),
                           spec=dict(selector=dict(app=service),ports=[dict(port=8080,targetPort=3000 if rest else 8080)]))
                sp.run(["docker","exec","-i",server,"kubectl","create","-f","-"],
                       input=json.dumps(dict(apiVersion="v1",kind="List",items=[pod,svc])).encode(),check=True,timeout=15)
                vip = kub("get","service",service,"-o","jsonpath={.spec.clusterIP}")
                until(lambda: kub("get","pod",service,"-o","jsonpath={.spec.nodeName}/{.status.containerStatuses[0].ready}")==name+"/true")
                mark("pod")
                def accessible():
                    url = "http://"+vip+":8080/"+("probe" if rest else "")
                    body = docker("exec",server,"wget","-T","2","-qO-",url)
                    return json.loads(body)==[{"id":ident}] if rest else body==ident
                until(accessible)
                mark("http")
                print(json.dumps(dict(round=i+1,rest=rest,times=times,archive=archive_size,ssh=bool(assets),fast=fast,ram=ram)),flush=True)
                kub("delete","service/"+service,"pod/"+service,"--wait=false")
            kub("delete","node",name)
            until(lambda: len(nodes.discover(kub))==1)


if __name__ == "__main__":
    parser=argparse.ArgumentParser()
    parser.add_argument("--rounds",type=int,choices=range(1,6),default=1)
    parser.add_argument("--rest", action="store_true", help="query PostgreSQL through the production REST image")
    parser.add_argument("--ssh-assets",type=Path)
    parser.add_argument("--compare",action="store_true")
    parser.add_argument("--ram", action="store_true",help="isolate large staging and worker writes in tmpfs")
    args = parser.parse_args()
    run(args.rounds,args.rest,args.ssh_assets,args.compare,args.ram)
