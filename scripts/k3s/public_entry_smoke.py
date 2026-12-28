"""Offline Docker/K3s: two HTTPS seats, etcd witness and an external L4 client.
Uses a small deterministic upstream instead of installing a second database.
"""
from contextlib import ExitStack
import json
from pathlib import Path
import secrets
import subprocess
import sys
import http.client
import socket
import ssl
import time
from unittest.mock import patch
import tempfile

sys.path.insert(0,str(Path(__file__).resolve().parent))
import p8_control as lab
import standard_entry as entry
import standard_gateway as gateway
import public_entry
import manager_watch


def run():
    net="sbi-ingress-"+secrets.token_hex(5)
    with ExitStack() as stack:
        path=Path(stack.enter_context(tempfile.TemporaryDirectory()))
        lab.docker("network","create","--internal",net)
        stack.callback(lab.docker,"network","rm",net)
        router=lab.docker("network","inspect","-f","{{(index .IPAM.Config 0).Gateway}}",net)
        def start(name,*opts):
            cid=lab.docker("run","-d","--pull=never","--name",net+"-"+name,"--network",net,*opts)
            stack.callback(lab.docker,"rm","-fv",cid)
            return cid
        def ip(cid):
            return lab.docker("inspect","-f","{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}",cid)
        lab.docker("save","-o",str(path/"images"),"rancher/mirrored-pause:3.6","nginx:alpine","haproxy:3.0")
        nodes=[]
        def call(*cmd,body=None,timeout=90):
            proc=subprocess.run(["docker","exec","-i",nodes[0]["name"],"kubectl","-n","default",*cmd],
                input=body,stdout=subprocess.PIPE,stderr=subprocess.PIPE,timeout=timeout)
            if proc.returncode:
                detail=proc.stderr[:300] if cmd[0]=="get" else "write or wait failed"
                raise RuntimeError(cmd[:2],detail)
            return proc.stdout.strip()
        for slot in "abw":
            name=net+"-"+slot
            opts=["server","--disable=traefik,servicelb,metrics-server,local-storage,coredns","--node-name",name]
            script='ip route add default via "$1"; shift; '
            if not nodes:
                opts.append("--cluster-init")
            else:
                opts+=["--server","https://"+nodes[0]["ip"]+":6443","--token-file","/run/token"]
                script+='until test -s /run/token; do sleep .2; done; '
            if slot=="w":
                opts+=["--disable-apiserver","--disable-controller-manager","--disable-scheduler",
                       "--node-taint=supabase-manager.io/starter-role=witness:NoSchedule"]
            cid=start(slot,"--privileged","--hostname",name,"-e","GOMEMLIMIT=384MiB","--memory","1500m","--cpus","2","--tmpfs","/run",
                "--tmpfs","/var/run","--entrypoint","sh","rancher/k3s:"+lab.NEW,"-ec",
                script+'exec k3s "$@"',"boot",router,*opts)
            if nodes:
                token=lab.docker("exec",nodes[0]["name"],"cat","/var/lib/rancher/k3s/server/token")
                subprocess.run(["docker","exec","-i",cid,"sh","-ec","umask 077; cat >/run/key; mv /run/key /run/token"],input=token.encode(),check=True)
            lab.wait(lambda:lab.runtime_ready(cid))
            if slot!="w":
                with (path/"images").open("rb") as f:
                    lab.docker("exec","-i",cid,"ctr","images","import","-",stdin=f)
            nodes.append(dict(name=name,ip=ip(cid)))
            lab.wait(lambda:lab.docker("exec",nodes[0]["name"],"kubectl","get","node/"+name,"-o","name"))
            call("wait","node/"+name,"--for=condition=Ready","--timeout=60s")
            nodes[-1]["uid"]=json.loads(call("get","node/"+name,"-o","json"))["metadata"]["uid"]
            print(slot,"Ready",flush=True)
        a,b,w=nodes
        root=dict(name="shop",namespace="default",operation=secrets.token_hex(16),evolution=dict(phase="complete",
                  ha=dict(identity=dict(db=a,replicas=[b],witness=w,starterRole="mixed"))))
        subprocess.run(["openssl","req","-x509","-newkey","rsa:2048","-nodes","-days","1","-subj","/CN=shop.test",
            "-addext","subjectAltName=DNS:shop.test","-keyout",str(path/"key"),"-out",str(path/"crt")],
            stderr=subprocess.PIPE,check=True)
        cert,key=(path/"crt").read_bytes(),(path/"key").read_bytes()
        gateway.verify_tls("shop.test",cert,key)
        keys=["test."+secrets.token_hex(8)+"."+secrets.token_urlsafe(32) for _ in range(2)]
        keys[0]="test.eyJyb2xlIjoiYW5vbiJ9."+secrets.token_urlsafe(32)
        def create(kind,name,**fields):
            meta=dict(name=name,annotations={entry.OWNER:root["operation"]})
            call("create","-f","-",body=json.dumps(dict(apiVersion="v1",kind=kind,metadata=meta,**fields)).encode())
        create("Secret","shop-storage-keys",immutable=True,stringData=dict(zip(("anon","service"),keys)))
        root.update(keysUID=json.loads(call("get","secret/shop-storage-keys","-o","json"))["metadata"]["uid"],
                    identity=dict(cluster=json.loads(call("get","namespace/kube-system","-o","json"))["metadata"]["uid"],
                                  namespaceUID=json.loads(call("get","namespace/default","-o","json"))["metadata"]["uid"]))
        for role,port in gateway.ROUTES.items():
            create("Service","shop-"+role,spec=dict(selector=dict(test="upstream"),ports=[dict(port=port,targetPort=80)]))
        for slot,node in zip("ab",(a,b)):
            call("run","fixture-"+slot,"--image=nginx:alpine","--labels=test=upstream","--overrides",
                 json.dumps(dict(spec=dict(nodeName=node["name"],automountServiceAccountToken=False))),
                 "--command","--","sh","-ec", """echo '{"version":"lab"}' >/usr/share/nginx/html/health
exec nginx -g 'daemon off;'""")
        call("wait","pod","-l","test=upstream","--for=condition=Ready","--timeout=60s")
        opts=dict(api_host="shop.test",inputs=(cert,key,gateway.auth.rules(None)))
        front=dict(api_host="shop.test",image="haproxy:3.0",port=gateway.PORT,nlb=True)
        gateway.deploy(call,root,**opts)
        entry.deploy(call,root,**front)
        lab.wait(lambda:entry.status(call,root)["phase"]=="ready")
        assert not gateway.deploy(call,root,**opts)["changed"] and not entry.deploy(call,root,**front)["changed"]
        print("both gateway pairs verified",flush=True)
        zones=[dict(ZoneId="lab-"+i,VSwitchId="vsw-"+i) for i in "ab"]
        group=public_entry.template(root,"vpc-lab",zones)["Resources"]["Targets"]["Properties"]
        hc=group["HealthCheckConfig"]
        assert hc["HealthCheckType"]=="Http" and hc["HealthCheckHttpCode"]==["http_2xx"]
        cfg=f"""global
  nbthread 1
defaults
  mode tcp
  timeout connect {hc["HealthCheckConnectTimeout"]}s
  timeout check {hc["HealthCheckConnectTimeout"]}s
  timeout client 10s
  timeout server 10s
listen ingress
  bind :443
  balance roundrobin
  option httpchk {hc["HttpCheckMethod"]} {hc["HealthCheckUrl"]}
  http-check expect status 200
"""
        for i,n in enumerate(group["Servers"]):
            cfg+=f'  server s{i} {n["ServerId"]}:{n["Port"]} check port {hc["HealthCheckConnectPort"]} inter {hc["HealthCheckInterval"]}s fall {hc["UnhealthyThreshold"]} rise {hc["HealthyThreshold"]} weight {n["Weight"]}'+"\n"
        (path/"lb").write_text(cfg)
        lb=start("lb","--entrypoint","sh","haproxy:3.0","-ec",
                 "until test -f /tmp/lb; do sleep .2; done; exec haproxy -db -f /tmp/lb")
        lab.docker("cp",str(path/"lb"),lb+":/tmp/lb")
        client=start("client","nginx:alpine","sleep","600")
        (path/"auth").write_text("apikey: "+keys[0]+"\n")
        for f in ("auth","crt"):
            lab.docker("cp",str(path/f),client+":/tmp/"+f)
        def status(*flags):
            return lab.docker("exec",client,"curl","-sS","--max-time","4","--cacert","/tmp/crt","--resolve",
                "shop.test:443:"+ip(lb),"https://shop.test/rest/v1/","-o","/dev/null","-w","%{http_code}",*flags)
        def serving():
            return status("-H","@/tmp/auth")=="200" and status()=="401" and status("-H","apikey: invalid")=="401"
        def observe():
            # Only the transport is redirected into the private Docker network.
            # The probe performs the actual TLS handshake, SNI, hostname and CA checks.
            cfg=dict(host="shop.test",identity=public_entry.v3_recovery.bind(root),
                     publicKey=keys[0],probeKey=probe_key)
            local,remote=socket.socketpair()
            with remote:
                proc=subprocess.Popen(["docker","exec","-i",client,"nc",ip(lb),"443"],
                                      stdin=remote,stdout=remote)
            def connect(connection):
                # The local end is AF_UNIX and cannot accept TCP_NODELAY on macOS.
                # Replace only HTTPConnection's raw transport setup, retaining
                # HTTPSConnection.connect and the complete certificate checks.
                assert (connection.host,connection.port)==("shop.test",443)
                local.settimeout(connection.timeout)
                connection.sock=local
            try:
                context=ssl.create_default_context(cafile=str(path/"crt"))
                with patch.object(http.client.HTTPConnection,"connect",connect),patch.object(ssl,"create_default_context",return_value=context):
                    receipt=manager_watch.probe(cfg,int(time.time()))
                assert receipt["ok"]
                manager_watch.accept(cfg,manager_watch.envelope(cfg,receipt),path,int(time.time()))
                assert manager_watch.private(path/("probe-"+root["operation"]+".json"))==receipt
            finally:
                local.close()
                if proc.poll() is None:
                    proc.terminate()
                proc.wait(timeout=5)
        probe_key=secrets.token_hex(32)
        lab.wait(serving,40)
        observe()
        print("External signed Auth health verified before loss",flush=True)
        lab.docker("pause",a["name"])
        try:
            lab.wait(lambda:lab.docker("exec",b["name"],"kubectl","get","--raw=/readyz/etcd")=="ok" and
                     lab.docker("exec",b["name"],"kubectl","get","node/"+a["name"],"-o",
                     'jsonpath={.status.conditions[?(@.type=="Ready")].status}')!="True",100)
            lab.wait(serving,60)
            observe()
            headers=lab.docker("exec",client,"curl","-sS","--max-time","5","--cacert","/tmp/crt",
                     "--resolve","shop.test:443:"+ip(lb),"https://shop.test/rest/v1/","-H","@/tmp/auth",
                     "-D","-","-o","/dev/null")
            assert "x-gate: b" in headers.lower().splitlines()
            print("External signed Auth health and HTTPS gateway B verified during loss",flush=True)
            print("A unavailable, external TLS via B: authenticated 200, missing and invalid 401",flush=True)
        finally:
            lab.docker("unpause",a["name"])


if __name__=="__main__":
    run()
