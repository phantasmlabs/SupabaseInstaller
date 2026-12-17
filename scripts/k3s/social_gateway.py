#!/usr/bin/env python3
"""Render private OAuth replicas and the K3s Manager bridge from Secret references."""
import argparse
import ipaddress
import json
import re
from urllib.parse import urlsplit


def _label(value):
    if not isinstance(value,str) or not re.fullmatch(r"[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?",value):
        raise ValueError("expected Kubernetes DNS label")
    return value


def _origin(value):
    u = urlsplit(value)
    if (not re.fullmatch(r"https://[a-zA-Z0-9.-]+(:[0-9]+)?",value)
            or not u.hostname or not u.port and ":" in u.netloc):
        raise ValueError("expected HTTPS origin")
    return value


def _probe(port,path):
    return dict(httpGet=dict(port=port,path=path),periodSeconds=5,timeoutSeconds=4,failureThreshold=3)


def _pod(component,image,tls_secret,port):
    if not image or any(c.isspace() for c in image):
        raise ValueError("expected offline image")
    container = dict(name=component,image=image,imagePullPolicy="Never",ports=[dict(containerPort=port)],
        env=[],securityContext=dict(allowPrivilegeEscalation=False,readOnlyRootFilesystem=True,
                                    capabilities=dict(drop=["ALL"])),
        livenessProbe=_probe(port,"/health/live"),readinessProbe=_probe(port,"/health/ready"),
        volumeMounts=[dict(name="bridge",mountPath="/run/social-tls",readOnly=True)],
        resources=dict(requests=dict(cpu="100m",memory="128Mi")))
    return dict(automountServiceAccountToken=False, enableServiceLinks=False,
        securityContext=dict(runAsNonRoot=True,runAsUser=10001,runAsGroup=10001,fsGroup=10001,
                             seccompProfile=dict(type="RuntimeDefault")),
        containers=[container],volumes=[dict(name="bridge",secret=dict(secretName=_label(tls_secret),
            defaultMode=0o440,items=[dict(key=k,path=k) for k in ("ca.crt","tls.crt","tls.key")]))])


def _service(namespace,name,labels,port):
    return dict(apiVersion="v1",kind="Service",metadata=dict(namespace=namespace,name=name),
                spec=dict(type="ClusterIP",selector=labels,ports=[dict(port=port,targetPort=port)]))


def _deployment(namespace,name,labels,pod):
    return dict(apiVersion="apps/v1",kind="Deployment",metadata=dict(namespace=_label(namespace),name=_label(name)),
                spec=dict(replicas=1,strategy=dict(type="Recreate"),selector=dict(matchLabels=labels),
                          template=dict(metadata=dict(labels=labels),spec=pod)))


def gateways(namespace, name, image, origin, tls_secret, *, replicas=2, nodes=None):
    """One probe Service per gateway. A shared Service routes requests across live pods."""
    _origin(origin)
    if type(replicas) is not int or replicas not in (1,2):
        raise ValueError("choose a single gateway or a pair")
    if nodes is not None and (not isinstance(nodes,(tuple,list)) or len(nodes)!=replicas
                              or len(set(nodes))!=replicas):
        raise ValueError("expected one distinct hostname per gateway")
    common = {"sbi-social-gateways":_label(name)}
    result = []
    for idx in range(replicas):
        key = name+("-b" if idx else "")
        labels = {**common,"sbi-social-instance":key}
        pod = _pod("gateway",image,tls_secret,8081)
        pod["containers"][0]["env"].append(dict(name="SOCIAL_BRIDGE_URL",value=origin))
        pod["affinity"] = dict(podAntiAffinity=dict(requiredDuringSchedulingIgnoredDuringExecution=[
            dict(labelSelector=dict(matchLabels=common),topologyKey="kubernetes.io/hostname")]))
        if nodes is not None:
            pod["nodeSelector"]={"kubernetes.io/hostname":_label(nodes[idx])}
        result.extend([_deployment(namespace,key,labels,pod),_service(namespace,key,labels,8081)])
    result.append(_service(namespace,_label(name+"-all"),common,8081))
    return result


def _public(value):
    if (not isinstance(value,str) or not re.fullmatch(
            r"https://(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}",value)
            or len(value)>261):
        raise ValueError("expected HTTPS domain without port or path")
    return value


def binding(record, call):
    """Take the destination from the installer-owned Service, never from UI input."""
    if not record or not record.get("database",{}).get("supabase"):
        raise ValueError("managed Supabase deployment required")
    operation = record["operation"]
    name, ns = _label(record["name"]), _label(record["namespace"])
    cluster = json.loads(call("get","namespace/kube-system","-o","json"))["metadata"]["uid"]
    if (cluster!=record["cluster"] or not re.fullmatch("[0-9a-f]{32}",operation)):
        raise ValueError("unexpected installation or cluster")
    db = record["database"]
    for resource in ("secret/"+name+"-pg-keys","service/"+name+"-auth"):
        obj = json.loads(call("get",resource,"-o","json"))
        meta = obj["metadata"]
        if (meta.get("namespace")!=ns or meta.get("deletionTimestamp")
                or meta["annotations"].get("supabase-manager.io/elastic-install")!=operation):
            raise ValueError("Auth resource replaced")
        if resource.startswith("secret/"):
            if meta["uid"]!=db["uid"] or not obj.get("immutable") or not obj["data"].get("service"):
                raise ValueError("Auth credential changed")
        else:
            spec = obj["spec"]
            expected = db.get("failover",{}).get("selector",{"sbi-elastic-pg":operation})
            if (spec["selector"]!=expected or spec.get("type")!="ClusterIP" or not any(
                    p["port"]==9999 and p.get("targetPort")==9999 for p in spec["ports"])):
                raise ValueError("unexpected Auth service")
            ip = ipaddress.IPv4Address(spec["clusterIP"])
            if not any(ip in ipaddress.IPv4Network(v) for v in ("10.0.0.0/8","172.16.0.0/12","192.168.0.0/16")):
                raise ValueError("expected private Auth address")
    return dict(operation=operation,name=name,namespace=ns,cluster=cluster,api=_public(record["project"]),
                site=_public(db["services"]["site"]),authIP=str(ip),tokenFile="/run/project/service")


def manager(project, *, image, credentials, pvc, tls_secret, public, login, grant_tls=None, replicas=2):
    if type(replicas) is not int or replicas not in (1,2):
        raise ValueError("expected one or two gateways")
    namespace = _label(project["namespace"])
    if (_public(public)==_public(login) or {public,login} & {project["site"],project["api"]}):
        raise ValueError("Manager and login require separate domains")
    # Version the immutable binding so an intentional Service recreation can roll forward.
    config = "social-binding-"+project["operation"]+"-"+project["authIP"].replace(".","-")
    binding_map = dict(apiVersion="v1",kind="ConfigMap",metadata=dict(namespace=namespace,name=_label(config)),
                       immutable=True,data={"project.json":json.dumps(project,sort_keys=True)})
    labels = {"sbi-social-manager":project["operation"]}
    pod = _pod("manager",image,tls_secret,8080)
    pod["terminationGracePeriodSeconds"]=40
    container = pod["containers"][0]
    container["ports"].append(dict(containerPort=8443))
    env = dict(SOCIAL_GATEWAY_ORIGIN=login,PUBLIC_ORIGIN=public,SECURE_COOKIES="true",
               SOCIAL_BRIDGE_ADDR=":8443",K3S_SOCIAL_GATEWAYS=str(replicas),K3S_SOCIAL_BINDING_FILE="/run/binding/project.json")
    container["env"] = [dict(name=k,value=v) for k,v in env.items()]
    refs = ["MASTER_ENCRYPTION_KEY","PROVISIONER_TOKEN","PROVISIONER_URL"]
    def mount(name,path,source,readonly=True):
        pod["volumes"].append(dict(name=name,**source))
        container["volumeMounts"].append(dict(name=name,mountPath=path,readOnly=readonly))
    mount("binding","/run/binding",dict(configMap=dict(name=config)))
    mount("project","/run/project",dict(secret=dict(secretName=_label(project["name"]+"-pg-keys"),
             defaultMode=0o440,items=[dict(key="service",path="service")])))
    mount("data","/var/lib/supabase-manager",dict(persistentVolumeClaim=dict(claimName=_label(pvc))),False)
    mount("tmp","/tmp",dict(emptyDir=dict(sizeLimit="64Mi")),False)
    if grant_tls:
        refs.extend(["SOCIAL_ETCD_ENDPOINTS","SOCIAL_GRANT_EPOCH"])
        mount("quorum","/run/grant-tls",dict(secret=dict(secretName=_label(grant_tls),defaultMode=0o440,
              items=[dict(key=k,path=k) for k in ("server-ca.crt","client.crt","client.key")])))
    for key in refs:
        container["env"].append(dict(name=key,valueFrom=dict(secretKeyRef=dict(name=_label(credentials),key=key))))
    # Only the control UI depends on Provisioner. Each gateway probes its own
    # mTLS bridge and ledger readiness before becoming a public endpoint.
    bridge = _service(namespace,"social-bridge",labels,8443)
    bridge["spec"]["publishNotReadyAddresses"] = True
    return [binding_map,_deployment(namespace,"social-manager",labels,pod),
            _service(namespace,"social-manager",labels,8080),bridge]


def render(project, args):
    if args.gateway_tls in (args.manager_tls,args.credentials,args.grant_tls):
        raise ValueError("use a dedicated gateway identity")
    docs = manager(project,image=args.manager_image,credentials=args.credentials,pvc=args.pvc,
                   tls_secret=args.manager_tls,public=args.manager_origin,login=args.login_origin,
                   grant_tls=args.grant_tls,replicas=1 if args.single else 2)
    return docs + gateways(project["namespace"],"oauth-gateway",args.gateway_image,
                           "https://social-bridge:8443",args.gateway_tls,replicas=1 if args.single else 2)


if __name__=="__main__":
    import sys
    from pathlib import Path
    sys.path.insert(0,str(Path(__file__).resolve().parent))
    import checkpoint
    import release
    parser = argparse.ArgumentParser(description=__doc__,allow_abbrev=False)
    parser.add_argument("--host-state",required=True,type=Path)
    parser.add_argument("--kubeconfig",required=True)
    for field in ("manager-image","gateway-image","credentials","pvc","manager-tls","gateway-tls",
                  "manager-origin","login-origin"):
        parser.add_argument("--"+field,required=True)
    parser.add_argument("--grant-tls")
    parser.add_argument("--single",action="store_true")
    args = parser.parse_args()
    try:
        record = checkpoint.snapshot(args.host_state)
        project = binding(record,release.kubectl(args.kubeconfig,record["namespace"]))
        print(json.dumps(dict(apiVersion="v1",kind="List",items=render(project,args))))
    except (KeyError,TypeError,ValueError,OSError):
        parser.error("unable to verify installation, project, private Auth service or deployment options")
