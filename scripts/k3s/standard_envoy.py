"""Offline, isolated TLS candidate. Never switch a live VIP from this renderer."""
import hashlib
import ipaddress
import json
from pathlib import Path
import re
import sys

if __name__ == "__main__":
    sys.path.insert(0,str(Path(__file__).resolve().parent))

import bundle
import runtime_catalog
import standard_gateway as gateway
from standard_entry import require, dns
import v3_auth_gateway

BASE = Path(__file__).with_name("supabase-envoy.json")
# SHA-256 of canonical JSON from the reviewed official YAML files. Do not
# promote a new listener/filter chain without rechecking the route contract.
REVIEWED = {"self-hosted/v0.8.7":"32a735939bd6681c2e7e50601d9b7cb944409e5f3875ff381ed318202464ce0c"}
IMAGE = "envoyproxy/envoy:v1.39.6"
PUBLIC = ("verify","callback","authorize")


def prepare(assets, path=BASE):
    catalog = runtime_catalog.catalog()[0]
    ref = catalog["selected"]
    require(ref==assets["ref"] and catalog["releases"][ref]["sha256"]==assets["sha256"])
    data = bundle.encode(assets["envoy"])
    require(hashlib.sha256(data).hexdigest()==REVIEWED[ref])
    if path.exists():
        require(bundle.small(path)==data)
    else:
        with path.open("xb") as f:
            f.write(data)


def official(path=BASE):
    raw = bundle.small(path)
    require(hashlib.sha256(raw).hexdigest()==REVIEWED[runtime_catalog.catalog()[0]["selected"]])
    return json.loads(raw)


def contract(host, addresses, cache=None):
    require(dns(host) and addresses.keys() >= gateway.ROUTES.keys()
            and addresses.keys() <= {*gateway.ROUTES,"system-bgsgs"})
    for role,addr in addresses.items():
        ip,port = addr.split(":")
        require(str(ipaddress.IPv4Address(ip))==ip and port==str(gateway.ROUTES.get(role,9000)))
    require(addresses.get("system-bgsgs")!=addresses["functions"])
    if cache:
        import standard_cache
        standard_cache.validate(cache["table"])
    return dict(host=host,tls=["TLSv1.2","TLSv1.3"],bodyBytes=50<<20,
                routes={"/"+k+"/v1/":dict(upstream=v,rewrite="/socket/" if k=="realtime" else "/",
                            host="realtime-dev.supabase-realtime:4000" if k=="realtime" else host)
                        for k,v in addresses.items() if k in gateway.ROUTES},
                oauth=["/auth/v1/"+k for k in PUBLIC],websocket="/realtime/v1/",
                realtimeAPI="/realtime/v1/api/",retries=0,mirror=False,nginxReadSeconds=3600,
                candidateFunctions=dict(totalSeconds=410,idleSeconds=160),
                denied=["/realtime/v1/api/tenants","/realtime/v1/api/openapi"],fallback=404,
                cacheFallback=dict(anonymousExactGetOnly=True,status=[502,503,504],readSeconds=5) if cache else None,
                cache=cache and cache["table"],cors="upstream",
                bgsgs=dict(prefix="/functions/v1/bgsgs/",rewrite="/bgsgs/",connectSeconds=1,
                           deniedInternal=["poll","reset","match"],bodyBytes=6<<20,methods=["POST","OPTIONS"],cors="*",
                           upstream=addresses["system-bgsgs"]) if "system-bgsgs" in addresses else None)


def policy(host, keys, opaque, system):
    require(len(set(keys))==len(keys)==2 and all(re.fullmatch(r"[\w-]+\.[\w-]+\.[\w-]{43}",k,re.ASCII) for k in keys))
    table = {k:k for k in keys}
    if opaque is not None:
        v3_auth_gateway.rules(opaque)
        require(bool(opaque))
        table.update({opaque["supabasePublishableKey"]:opaque["anonKeyAsymmetric"],
                      opaque["supabaseSecretKey"]:opaque["serviceRoleKeyAsymmetric"]})
    init = ",".join('["'+k+'"]="'+v+'"' for k,v in table.items())
    return ('local keys={'+init+'}\nlocal host="'+host+'"\nlocal system='+str(system).lower()+'\n'+r"""
function envoy_on_request(h)
 local hdr=h:headers()
 local function deny(s) h:respond({[":status"]=s,["cache-control"]="no-store"},"") end
 local authority=string.lower(hdr:get(":authority") or ""):gsub(":%d+$","")
 if authority~=host then return deny("421") end
 local url=hdr:get(":path") or ""
 local path=url:match("^[^?]*")
 local lower=path:lower()
 if lower:find("^/realtime/v1/api/tenants") or lower:find("^/realtime/v1/api/openapi") then return deny("403") end
 if lower:find("^/functions/v1/_internal") then return deny("404") end
 local bg=path:find("^/functions/v1/bgsgs/")
 if lower=="/functions/v1/bgsgs" or lower:find("^/functions/v1/bgsgs/") then
  if not system or not bg or lower:find("/internal/") or lower:find("/internal$") or path:find("%%") then return deny("404") end
 end
 for _,name in ipairs({"x-envoy-retry-on","x-envoy-retry-grpc-on","x-envoy-max-retries","x-envoy-hedge-on-per-try-timeout","x-envoy-upstream-rq-timeout-ms","x-envoy-upstream-rq-per-try-timeout-ms","x-envoy-expected-rq-timeout-ms","x-envoy-original-path","x-forwarded-host","x-forwarded-for"}) do hdr:remove(name) end
 hdr:replace("x-forwarded-proto","https")
 hdr:replace("x-forwarded-for",h:streamInfo():downstreamRemoteAddress():gsub(":%d+$",""))
 if path=="/auth/v1/verify" or path=="/auth/v1/authorize" or path=="/auth/v1/callback" then return end
 if system and bg then
  hdr:remove("x-bgsgs-clock")
  hdr:replace("x-forwarded-host",host)
  if hdr:get(":method")=="OPTIONS" then
   return h:respond({[":status"]="204",["access-control-allow-origin"]="*",["access-control-allow-methods"]="POST, OPTIONS",["access-control-allow-headers"]="authorization, apikey, content-type, x-bgsgs-token, x-bgsgs-agent, x-client-info"})
  end
 end
 local key=hdr:get("apikey")
 local query=url:match("%?(.*)$") or ""
 local found=nil
 for v in ("&"..query):gmatch("&apikey=([^&]*)") do
  if found or (key and key~=v) then return deny("401") end
  found=v
 end
 key=key or found
 local jwt=keys[key]
 if not jwt then return deny("401") end
 if system and bg and hdr:get(":method")~="POST" then return deny("405") end
 local bearer=hdr:get("authorization")
 if not bearer or bearer=="" or bearer=="Bearer "..key then hdr:replace("authorization","Bearer "..jwt) end
 hdr:replace("apikey",jwt)
end
""")


def configuration(host,slot,keys,addresses,opaque=None,cache=None,base=BASE):
    contract(host,addresses,cache)
    # Shared-cache installations stay on Nginx until cache equivalence is proven.
    require(not cache and slot in ("a","b"))
    docs = official(base)
    bootstrap = docs["envoy.yaml"]
    bootstrap.pop("dynamic_resources")
    bootstrap.pop("admin")
    listener, = docs["lds.template.yaml"]["resources"]
    listener.pop("@type")
    listener["address"]["socket_address"]["port_value"]=8443
    chain, = listener["filter_chains"]
    chain["transport_socket"] = dict(name="envoy.transport_sockets.tls",typed_config={
        "@type":"type.googleapis.com/envoy.extensions.transport_sockets.tls.v3.DownstreamTlsContext",
        "common_tls_context":dict(tls_params=dict(tls_minimum_protocol_version="TLSv1_2",tls_maximum_protocol_version="TLSv1_3"),
            tls_certificates=[dict(certificate_chain=dict(filename="/cfg/tls.crt"),private_key=dict(filename="/cfg/tls.key"))])})
    manager = chain["filters"][0]["typed_config"]
    manager.pop("access_log")
    manager["stream_idle_timeout"]="3600s"
    manager["xff_num_trusted_hops"]=0
    old, = manager["route_config"]["virtual_hosts"]
    original = {r["match"]["prefix"]:r["route"] for r in old["routes"] if "prefix" in r["match"] and "route" in r}
    routes = []
    def route(prefix,upstream,rewrite,**options):
        routes.append(dict(match=dict(prefix=prefix),route=dict(cluster=upstream,prefix_rewrite=rewrite,
                          timeout="0s",**options)))
    system = "system-bgsgs" in addresses
    if system:
        route("/functions/v1/bgsgs/","system-bgsgs","/bgsgs/")
        routes[-1]["typed_per_filter_config"]={"envoy.filters.http.buffer":{
            "@type":"type.googleapis.com/envoy.extensions.filters.http.buffer.v3.BufferPerRoute",
            "buffer":{"max_request_bytes":6<<20}}}
    realtime = "realtime-dev.supabase-realtime:4000"
    route("/realtime/v1/api/","realtime","/api/",host_rewrite_literal=realtime)
    for role in gateway.ROUTES:
        prefix="/"+role+"/v1/"
        src=original[prefix]
        require(src["cluster"]==role)
        route(prefix,role,src["prefix_rewrite"])
        if role=="functions":
            require(src["timeout"]=="410s" and src["idle_timeout"]=="160s")
            routes[-1]["route"].update(timeout=src["timeout"],idle_timeout=src["idle_timeout"])
        if role=="realtime":
            routes[-1]["route"]["host_rewrite_literal"]=realtime
            routes[-1]["typed_per_filter_config"]={"envoy.filters.http.buffer":{
                "@type":"type.googleapis.com/envoy.extensions.filters.http.buffer.v3.BufferPerRoute","disabled":True}}
    routes.append(dict(match=dict(prefix="/"),direct_response=dict(status=404)))
    manager["route_config"]["virtual_hosts"]=[dict(name="project",domains=["*"],routes=routes,
        response_headers_to_add=[dict(header=dict(key="x-gate",value=slot),append_action="OVERWRITE_IF_EXISTS_OR_ADD")])]
    def http(kind,proto,**kwargs):
        return dict(name="envoy.filters.http."+kind,typed_config={
            "@type":"type.googleapis.com/envoy.extensions.filters.http."+kind+".v3."+proto,**kwargs})
    manager["http_filters"]=[http("lua","Lua",default_source_code=dict(inline_string=policy(host,keys,opaque,system))),
                             http("buffer","Buffer",max_request_bytes=50<<20),http("router","Router")]
    clusters = []
    originals = {c["name"]:c for c in docs["cds.yaml"]["resources"]}
    for role,addr in addresses.items():
        ip,port=addr.split(":")
        src=originals["functions" if role=="system-bgsgs" else role]
        upstream=dict(name=role,type="STATIC",lb_policy=src["lb_policy"],connect_timeout="1s" if role=="system-bgsgs" else src["connect_timeout"],
                      load_assignment=dict(cluster_name=role,endpoints=[dict(lb_endpoints=[dict(endpoint=dict(
                          address=dict(socket_address=dict(address=ip,port_value=int(port)))))])]))
        clusters.append(upstream)
    bootstrap["static_resources"]=dict(listeners=[listener],clusters=clusters)
    return bundle.encode(bootstrap)


def audit(args):
    """Export only a verified managed Nginx contract, never the key-bearing configuration."""
    import base64
    import checkpoint
    import cluster_join
    import project_starter
    import standard_entry
    import starter_evolve
    call,nodes,_ = cluster_join._cluster(args)
    root = checkpoint.snapshot(project_starter._state(args))
    host,_,table,_ = project_starter.entry_binding(args,root)
    layout = root["evolution"]["ha"]["identity"]
    require(standard_entry.managed(call,root) and root["evolution"]["phase"]=="complete")
    starter_evolve.guard(call,layout,args.operation)
    starter_evolve.live_witness(call,layout)
    state = project_starter.status(args,call,nodes)
    require(state["phase"]=="protected" and state["automatic"] and state["synchronous"])
    addresses = gateway.upstreams(call,root)
    keys = gateway.legacy_keys(call,root)
    cache = dict(table=table) if table else None
    if cache:
        import standard_redis
        cache["redis"] = standard_redis.deploy(call,root,preview=True)
        require(not cache["redis"]["changed"])
    require(not gateway.deploy(call,root,api_host=host,preview=True,cache=cache)["changed"])
    rules = v3_auth_gateway.include_path(root)
    opaque = v3_auth_gateway.rules(None)
    if rules.exists():
        v3_auth_gateway.check(rules)
        opaque = rules.read_bytes()
    for slot in ("a","b"):
        name = root["name"]+"-gateway-"+slot
        data = gateway.owned(call,root,"secret",name)["data"]
        deploy = gateway.owned(call,root,"deployment",name)
        template = deploy["spec"]["template"]
        require(template["metadata"]["annotations"][gateway.REV]==hashlib.sha256(json.dumps(data,sort_keys=True).encode()).hexdigest())
        status = deploy["status"]
        require(status["observedGeneration"]==deploy["metadata"]["generation"]
                and all(status.get(field)==1 for field in ("updatedReplicas","readyReplicas","replicas","availableReplicas")))
        require(base64.b64decode(data["nginx.conf"],validate=True)==gateway.configuration(host,slot,keys,addresses,cache))
        require(base64.b64decode(data["opaque.conf"],validate=True)==opaque)
        gateway.verify_tls(host,base64.b64decode(data["tls.crt"],validate=True),base64.b64decode(data["tls.key"],validate=True))
    require(checkpoint.snapshot(project_starter._state(args))==root)
    official()
    return dict(release=runtime_catalog.catalog()[0]["selected"],current="nginx",candidate=IMAGE,
                contract=contract(host,addresses,cache),trafficSwitch=False)


if __name__=="__main__":
    import os
    from argparse import Namespace
    require(sys.argv[1:]==["--audit"])
    args = Namespace(kubeconfig="/etc/rancher/k3s/k3s.yaml",**{
        k:os.environ["SBI_JOIN_"+k.upper()] for k in
        ("cluster","namespace","namespace_uid","operation","project","server")})
    print(json.dumps(audit(args),sort_keys=True))
