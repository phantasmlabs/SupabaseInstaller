"""Opt-in internal K3s lab. B must read A's object and refresh A's token, then vice versa."""
import ipaddress
import json
from pathlib import Path
import secrets

from compute import require
import elastic_services
from v3_dual import S3, owned


def verify(call, args, record, session=None, *, isolated=False):
    a, b = args.database_node, args.replica_node[0]
    require(a.startswith("sbi-v3-") and record["namespace"] == args.namespace == "lab"
            and args.name == record["name"] == "shop" and args.project_origin == "https://app.example.test",
            "ephemeral mixed-node lab only")
    hosts = {a:{}, b:{}}
    for role in ("auth", "storage"):
        ref = "shop-"+role
        data = json.loads(call("get", "endpoints/"+ref, "-o", "json"))
        addresses = [v for subset in data.get("subsets", []) for v in subset.get("addresses", [])]
        require(len(addresses) == 2 and {v["nodeName"] for v in addresses} == {a,b},
                "both application seats must be ready")
        for endpoint in addresses:
            hosts[endpoint["nodeName"]][role] = str(ipaddress.IPv4Address(endpoint["ip"]))
    for node in hosts:
        hosts[node]["realtime"] = owned(call, record, "service", "shop-realtime")["spec"]["clusterIP"]

    # Use a short-lived client on A so the SDK does not consume the server's
    # memory allocation. Only test client credentials and the S3 CA are needed.
    template = owned(call, record, "deployment", "shop-storage")["spec"]["template"]["spec"]
    storage, = template["containers"]
    require(storage["image"] == elastic_services.IMAGES["storage"], "unverified probe image")
    fields = {*S3, "ANON_KEY", "SERVICE_KEY", "NODE_EXTRA_CA_CERTS"}
    container = dict(name="probe", image=storage["image"], imagePullPolicy="Never",
                     command=["node","-e","setTimeout(()=>{}, 240000)"],
                     env=[e for e in storage["env"] if e["name"] in fields],
                     securityContext=dict(allowPrivilegeEscalation=False),
                     resources=dict(limits=dict(memory="256Mi")),
                     volumeMounts=[m for m in storage["volumeMounts"] if m["name"]=="s3-ca"])
    name = "dual-probe-"+secrets.token_hex(5)
    client = dict(apiVersion="v1",kind="Pod",metadata=dict(name=name,namespace="lab"),
                  spec=dict(nodeName=a,restartPolicy="Never",enableServiceLinks=False,terminationGracePeriodSeconds=1,
                            automountServiceAccountToken=False,containers=[container],
                            volumes=[v for v in template["volumes"] if v["name"]=="s3-ca"]))
    script = Path(__file__).with_name("core_apps_probe.cjs").read_text()
    call("create","-f","-",body=json.dumps(client).encode())
    try:
        call("wait","pod/"+name,"--for=condition=Ready","--timeout=45s")
        for node in (a,b,a):
            # The SDK always runs in its own cgroup. The tenant endpoint
            # is checked from the existing allowed Storage path under isolation.
            if isolated:
                import v3_apps
                v3_apps.wait_tenant(call,record["name"])
            result = json.loads(call("exec","-i","pod/"+name,"--","node","-e",script,
                                     body=json.dumps(dict(hosts=hosts[node],session=session,tenantChecked=isolated)).encode()))
            require("failed" not in result, "dual application check failed on "+node+": "+result.get("failed",""))
            require(result.get("id") and result.get("refresh") and
                    (not session or session["id"]==result["id"]), "session continuity failed")
            session = result
        print("Auth session refresh and shared Storage bytes verified A -> B -> A",flush=True)
        return session
    finally:
        call("delete","pod/"+name,"--timeout=45s")
