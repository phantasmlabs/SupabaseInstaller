"""Bind a preallocated Alibaba HaVip only to local, healthy HAProxy endpoints."""
import json
from standard_entry import ENTRY, OWNER, binding, fetch, require, _matches


def exclusive(call, record, havip):
    name = record["name"] + ("-vip" if havip else "-havip")
    refs = ["service/"+name, *["deployment/"+name+"-"+slot for slot in "abc"]]
    refs.append("lease/"+name if havip else "service/"+name+"-h")
    require(not call("get", *refs, "--ignore-not-found", "-o", "name").strip())


def status(call, record, vip):
    import standard_havip
    return standard_havip.status(call, record, vip)


def services(call, record, vip, preview=True):
    _, ns, op = binding(record)
    missing = []
    existing = []
    for health in (True, False):
        name = record["name"] + ("-havip-h" if health else "-havip")
        meta = dict(name=name, namespace=ns, labels={ENTRY:op}, annotations={OWNER:op})
        spec = dict(type="ClusterIP", selector={ENTRY:op},
                    ports=[dict(protocol="TCP", port=8404 if health else 443,
                                targetPort=8404 if health else 8443)])
        if health:
            spec.update(internalTrafficPolicy="Local")
        else:
            spec.update(externalIPs=[vip], externalTrafficPolicy="Local")
        obj = dict(apiVersion="v1", kind="Service", metadata=meta, spec=spec)
        old = fetch(call, "service/"+name, ns, op)
        existing.append(old)
        if old:
            actual = old["spec"]
            require(_matches(old,obj) and actual["selector"] == spec["selector"]
                    and actual.get("externalIPs",[]) == spec.get("externalIPs",[])
                    and actual.get("clusterIP") not in ("None", "", None))
        else:
            missing.append(obj)
    if not preview:
        for obj in missing:
            call("create","-f","-",body=json.dumps(obj).encode())
    return existing


def deploy(call, record, vip, preview=False):
    import standard_havip
    standard_havip.deploy(call, record, vip, preview=True)
    if not preview:
        services(call, record, vip, preview=False)
        standard_havip.deploy(call, record, vip)
