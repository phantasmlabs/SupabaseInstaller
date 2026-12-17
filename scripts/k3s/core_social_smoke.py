"""Isolated P4 fixture. Uses a private CA, no DNS and no external platform access."""
import base64
import json
import os
from pathlib import Path
import subprocess
import p8_control as lab


def build(root):
    env = dict(os.environ, TMPDIR=str(root), GOOS="linux", GOARCH="arm64", CGO_ENABLED="0")
    subprocess.run(["go","build","-tags","sociallab","-o",root/"lab","./apps/manager/cmd/social-lab"],
                   check=True, env=env, cwd=Path(__file__).resolve().parents[2])


class Social:
    def __init__(self, root, call, nodes, record):
        self.root, self.call, self.nodes, self.record = root, call, nodes, record
        for node in nodes:
            lab.docker("exec",node["name"],"mkdir","-p","/opt")
            lab.docker("cp", str(root/"lab"), node["name"]+":/opt/social-lab")
        self.manager = self.service("lab-manager",8443)
        self.proxy = self.service("lab-tunnel",3128)
        def ssl(*args):
            subprocess.run(["openssl",*args],cwd=root,check=True,stderr=subprocess.DEVNULL)
        ssl("req","-x509","-newkey","rsa:2048","-nodes","-days","1","-subj","/CN=Lab",
            "-addext","basicConstraints=critical,CA:TRUE","-keyout","ca.key","-out","ca.crt")
        for name, alt in (("server","IP:"+self.manager),("client","DNS:oauth-gateway"),("login","DNS:login.example.com")):
            ssl("req","-new","-newkey","rsa:2048","-nodes","-subj","/CN="+name,"-keyout","tls.key","-out","req")
            (root/"ext").write_text("subjectAltName="+alt+"\nextendedKeyUsage="+("clientAuth" if name=="client" else "serverAuth")+"\n")
            ssl("x509","-req","-in","req","-CA","ca.crt","-CAkey","ca.key","-CAcreateserial","-days","1","-extfile","ext","-out","tls.crt")
            self.secret(name,["tls.key","tls.crt","ca.crt"])
        self.secret("lab-root",["ca.crt"])
        for name in ("app","platform"):
            ssl("genrsa","-out",name+".key","2048")
        self.secret("alipay",["app.key","platform.key"])

    def create(self, kind, name, **kwargs):
        self.call("create","-f","-",body=json.dumps(dict(apiVersion="v1",kind=kind,metadata=dict(name=name),**kwargs)).encode())

    def secret(self, name, files):
        self.create("Secret",name,immutable=True,data={f:base64.b64encode((self.root/f).read_bytes()).decode() for f in files})

    def service(self, name, port):
        self.create("Service",name,spec=dict(selector={"lab-role":name},ports=[dict(port=port)]))
        return self.ip(name)

    def ip(self,name):
        return self.call("get","service/"+name,"-o","jsonpath={.spec.clusterIP}").decode()

    def auth(self,pod):
        for c in pod["containers"]:
            if c["name"]=="auth":
                c["env"].extend([dict(name="SSL_CERT_FILE",value="/run/root/ca.crt"),
                                 dict(name="HTTPS_PROXY",value="http://"+self.proxy+":3128")])
                self.mount(pod,c,"lab-root","/run/root")

    @staticmethod
    def mount(pod,c,name,path,source=None):
        pod.setdefault("volumes",[]).append(dict(name=name,**(source or dict(secret=dict(secretName=name)))))
        c.setdefault("volumeMounts",[]).append(dict(name=name,mountPath=path,readOnly=name!="data"))

    def binary(self,pod,c,mode):
        c["command"]=["/lab"]
        c.setdefault("env",[]).append(dict(name=mode,value="1"))
        self.mount(pod,c,"binary","/lab",dict(hostPath=dict(path="/opt/social-lab",type="File")))
        self.mount(pod,c,"alipay","/run/alipay")

    def start(self, manager_index=1):
        from social_gateway import binding as project_binding, gateways
        binding=project_binding(self.record,self.call)
        self.create("ConfigMap","binding",data={"project.json":json.dumps(binding)})
        c=dict(name="manager",image=lab.BOX,imagePullPolicy="Never",env=[
            dict(name="SOCIAL_GATEWAY_ORIGIN",value="https://login.example.com"),
            dict(name="K3S_SOCIAL_BINDING_FILE",value="/run/binding/project.json")],
            readinessProbe=dict(httpGet=dict(path="/ready",port=8080),periodSeconds=2))
        pod=dict(nodeName=self.nodes[manager_index]["name"],containers=[c],automountServiceAccountToken=False)
        self.binary(pod,c,"K3S_LAB")
        self.mount(pod,c,"server","/run/social-tls")
        self.mount(pod,c,"data","/data",dict(emptyDir={}))
        self.mount(pod,c,"binding","/run/binding",dict(configMap=dict(name="binding")))
        self.mount(pod,c,"keys","/run/project",dict(secret=dict(secretName="shop-pg-keys",items=[dict(key="service",path="service")])))
        self.call("create","-f","-",body=json.dumps(dict(apiVersion="v1",kind="Pod",metadata=dict(name="manager",labels={"lab-role":"lab-manager"}),spec=pod)).encode())
        self.call("wait","pod/manager","--for=condition=Ready","--timeout=60s")
        print("Manager registration ready",flush=True)
        for item in gateways("lab","lab-login",lab.BOX,"https://"+self.manager+":8443","client",nodes=[n["name"] for n in self.nodes[:2]]):
            if item["kind"]=="Deployment":
                t=item["spec"]["template"]
                t["metadata"]["labels"]["lab-role"]="lab-tunnel"
                pod=t["spec"]
                c=pod["containers"][0]
                self.binary(pod,c,"K3S_GATEWAY")
                self.mount(pod,c,"login","/run/login")
            self.call("create","-f","-",body=json.dumps(item).encode())
        self.wait_pair()

    def restart_manager(self):
        def status():
            pod=json.loads(self.call("get","pod/manager","-o","json"))
            return pod["metadata"]["uid"],pod["status"]["containerStatuses"][0]
        uid,old=status()
        try:
            self.call("exec","pod/manager","--","sh","-ec","kill -TERM 1")
        except RuntimeError:
            pass  # container exit may close the exec stream
        def restored():
            current,live=status()
            return (uid==current and live["ready"] and live["restartCount"]>old["restartCount"]
                    and live["containerID"]!=old["containerID"])
        lab.wait(restored,seconds=60)
        self.wait_pair()
        print("Manager restarted with pending grants",flush=True)

    def single(self):
        self.call("scale","deployment/lab-login-b","--replicas=0")
        lab.wait(lambda:not json.loads(self.call("get","pods","-l","sbi-social-instance=lab-login-b","-o","json"))["items"])

    def pair(self,nodes):
        self.nodes = nodes
        host=nodes[1]["name"]
        lab.docker("exec",host,"mkdir","-p","/opt")
        lab.docker("cp",str(self.root/"lab"),host+":/opt/social-lab")
        self.call("patch","deployment/lab-login-b","--type=merge","-p",json.dumps(
            {"spec":{"replicas":1,"template":{"spec":{"nodeSelector":{"kubernetes.io/hostname":host}}}}}))
        self.wait_pair()

    def wait_pair(self):
        for deployment in ("lab-login","lab-login-b"):
            self.call("rollout","status","deployment/"+deployment,"--timeout=60s")
        def ready():
            rows=json.loads(self.call("get","pods","-l","lab-role=lab-tunnel","-o","json"))["items"]
            hosts={p["spec"]["nodeName"]:p["status"]["podIP"] for p in rows
                   if p["status"].get("containerStatuses") and all(c["ready"] for c in p["status"]["containerStatuses"])}
            if not all(n["name"] in hosts for n in self.nodes[:2]):
                return False
            self.targets=[hosts[n["name"]] for n in self.nodes[:2]]
            return True
        lab.wait(ready)
        print("two mTLS gateways on distinct nodes ready",flush=True)

    def target(self,after):
        return dict(ip=self.targets[int(after)],project="ha.k3s-"+self.record["operation"])
