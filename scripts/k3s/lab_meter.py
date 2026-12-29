"""Backend counters in disposable two-replica Envoy labs only."""
import json
from types import SimpleNamespace


def traffic(call,meters,roles):
    import http.client
    import io
    from collections import Counter
    totals={role:Counter() for role in roles}
    for name in meters:
        raw=call("exec","pod/"+name,"-c","meter","--","bash","-ec",r"""
    exec 3<>/dev/tcp/127.0.0.1/9901
    printf 'GET /clusters?format=json HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n' >&3
    cat <&3""",timeout=10)
        # kubectl wrappers may strip the trailing CRLF of a chunked reply.
        response=http.client.HTTPResponse(SimpleNamespace(makefile=lambda *_:io.BytesIO(raw+b"\r\n\r\n")))
        response.begin()
        if response.status!=200:
            raise ValueError("Envoy status unavailable")
        clusters=json.loads(response.read())["cluster_statuses"]
        for role in roles:
            cluster,=[c for c in clusters if c["name"]==role]
            for host in cluster["host_statuses"]:
                count,=[v for v in host["stats"] if v["name"]=="rq_total"]
                totals[role][host["address"]["socket_address"]["address"]]+=int(count.get("value",0))
    for role,counts in totals.items():
        pods=call("get","pods","-l","app.kubernetes.io/instance=shop,app.kubernetes.io/component="+role,"-o","json")
        ready={p["status"]["podIP"] for p in json.loads(pods)["items"]
               if any(c["type"]=="Ready" and c["status"]=="True" for c in p["status"]["conditions"])}
        if len(ready)!=2 or ready!=counts.keys() or min(counts.values())<=0:
            raise ValueError(role+" missing backend traffic")
        print(role,"cumulative requests per ready backend",sorted(counts.values()),flush=True)
    return {role:sorted(counts.values()) for role,counts in totals.items()}
