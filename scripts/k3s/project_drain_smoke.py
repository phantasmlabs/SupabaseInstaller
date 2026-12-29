"""Opt-in, isolated two-node K3s migration check with small HTTP fixtures."""
import json
import secrets
import subprocess
import tempfile
from types import SimpleNamespace
from unittest.mock import patch

import cluster_join
import compute_nodes
import project_balance
import project_drain
import workloads
from p8_control import docker, runtime_ready, wait


def main():
    name = "sbi-withdraw-" + secrets.token_hex(5)
    image = "busybox:1.37.0"
    net = docker("network","create","--internal",name)
    created = []
    try:
        gateway = docker("network","inspect","-f","{{(index .IPAM.Config 0).Gateway}}",net)

        def start(role, command):
            cid = docker("run","-d","--privileged","--pull=never","--network",net,
                         "--name",name+"-"+role,"--tmpfs","/run","--tmpfs","/var/run",
                         "--entrypoint","/bin/sh","rancher/k3s:v1.34.5-k3s1","-ec",
                         'ip route add default via "$1"; '+command,"boot",gateway)
            created.append(cid)
            return cid

        server = start("server","exec k3s server --node-name anchor --disable=traefik,servicelb,coredns,metrics-server,local-storage --disable-network-policy")
        wait(lambda:runtime_ready(server))

        def call(*argv,body=None,timeout=60):
            return subprocess.run(["docker","exec","-i",server,"kubectl",*argv],input=body or b"",
                                  timeout=timeout,check=True,stdout=subprocess.PIPE).stdout

        def get(kind):
            return json.loads(call("get",kind,"-o","json"))

        wait(lambda:call("get","--raw=/readyz")==b"ok")
        ip = docker("inspect","-f","{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}",server)
        agent = start("agent","until test -s /run/token; do sleep 1; done; exec k3s agent --node-name worker --token-file /run/token --server https://"+ip+":6443")
        token = docker("exec",server,"cat","/var/lib/rancher/k3s/server/agent-token")
        subprocess.run(["docker","exec","-i",agent,"sh","-c","umask 077; cat >/run/in; mv /run/in /run/token"],input=token.encode(),check=True)
        del token
        wait(lambda:runtime_ready(agent))
        with tempfile.TemporaryFile() as images:
            subprocess.run(["docker","save",image,"rancher/mirrored-pause:3.6"],stdout=images,check=True)
            for cid in created:
                images.seek(0)
                docker("exec","-i",cid,"ctr","images","import","-",stdin=images)
        wait(lambda:len([n for n in compute_nodes.discover(call) if n["schedulable"]])==2)
        args = SimpleNamespace(project="shop",namespace="default",server=ip,operation=secrets.token_hex(16),
                               cluster=get("namespace/kube-system")["metadata"]["uid"],kubeconfig="/fixture",
                               namespace_uid=get("namespace/default")["metadata"]["uid"])
        call("label","node/worker",cluster_join.PROJECT+"="+args.operation)
        worker = next(n for n in compute_nodes.discover(call) if n["name"]=="worker")
        worker = {k:worker[k] for k in ("ip","uid","name")}
        manifest = workloads.render("default","shop","shop-api")
        for item in manifest["items"]:
            item["metadata"]["annotations"]={cluster_join.OWNER:args.operation}
            if item["kind"]=="Deployment":
                pod = item["spec"]["template"]["spec"]
                pod["nodeName"]="anchor"
                pod["terminationGracePeriodSeconds"]=1
                pod.pop("volumes")
                container, = pod["containers"]
                port=str(container["ports"][0]["containerPort"])
                for key in ("startupProbe","readinessProbe","livenessProbe","volumeMounts","args","envFrom"):
                    container.pop(key,None)
                container.update(image=image,command=["httpd","-f","-p",port,"-h","/tmp"],
                                 env=[dict(name="PGRST_DB_POOL",value="4")],
                                 readinessProbe=dict(tcpSocket=dict(port=int(port)),periodSeconds=1))
        call("create","-f","-",body=json.dumps(manifest).encode())
        call("create","deployment","shop-pg","--image="+image,"--replicas=0")
        call("annotate","deployment/shop-pg",cluster_join.OWNER+"="+args.operation)
        for role in project_balance.ROLES:
            call("rollout","status","deployment/shop-"+role,"--timeout=75s",timeout=90)
        with patch.object(cluster_join.release,"kubectl",return_value=call), patch.dict(compute_nodes.ROLES,rest=image,functions=image):
            project_balance.apply(args,worker)
            print("Both services ready across two nodes",flush=True)
            project_drain.preflight(args,worker)
            project_drain.drain(args,worker)
            print("Migrated and drained",flush=True)
            docker("stop","-t","4",agent)
            if not project_drain.finish(args,worker):
                raise RuntimeError("Removal not confirmed")
            print("Pinned worker removed, remaining:",[n["name"] for n in compute_nodes.discover(call)])
    finally:
        for cid in reversed(created):
            docker("rm","-fv",cid)
        docker("network","rm",net)


if __name__=="__main__":
    main()
