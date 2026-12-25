"""Offline, isolated TLS candidate. Never switch a live VIP from this renderer."""
import hashlib
import hmac
import ipaddress
import json
import os
from pathlib import Path
import re
import stat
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


def anonymous_cache(anon,table):
    """Read through the existing local agent only for an unqualified anonymous GET."""
    import standard_cache
    name = standard_cache.validate(table)
    return 'local anon="'+anon+'"\nlocal public="/'+name+'"\n'+r"""
local allowed={[":method"]=true,[":path"]=true,[":authority"]=true,[":scheme"]=true,
  ["apikey"]=true,["authorization"]=true,["user-agent"]=true,["x-client-info"]=true,
  ["x-request-id"]=true,["x-forwarded-proto"]=true,["x-forwarded-for"]=true,
  ["accept-encoding"]=true,["accept"]=true,["origin"]=true}
local function cached(h,hdr,url,key)
 if url~="/rest/v1"..public or hdr:get(":method")~="GET" or key~=anon
    or hdr:get("authorization")~="Bearer "..anon then return false end
 local accept=hdr:get("accept")
 if accept and accept~="*/*" and accept~="application/json" then return false end
 for name,_ in pairs(hdr) do if not allowed[name] then return false end end
 local body=h:body()
 if body and body:length()>0 then return false end
 local reply,data=h:httpCall("shared-read",{[":method"]="GET",[":authority"]=host,
  [":path"]=public,["authorization"]="Bearer "..anon,["apikey"]=anon},nil,5000)
 local status=reply[":status"]
 if status=="502" or status=="503" or status=="504" then return false end
 local out={[":status"]=status,["cache-control"]="private, no-store"}
 for _,k in ipairs({"content-type","content-location","content-range","content-profile","x-sbi-cache"}) do
  if reply[k] then out[k]=reply[k] end
 end
 h:respond(out,data)
 return true
end
"""


def policy(host, keys, opaque, system, cache=None):
    require(len(set(keys))==len(keys)==2 and all(re.fullmatch(r"[\w-]+\.[\w-]+\.[\w-]{43}",k,re.ASCII) for k in keys))
    table = {k:k for k in keys}
    if opaque is not None:
        v3_auth_gateway.rules(opaque)
        require(bool(opaque))
        table.update({opaque["supabasePublishableKey"]:opaque["anonKeyAsymmetric"],
                      opaque["supabaseSecretKey"]:opaque["serviceRoleKeyAsymmetric"]})
    init = ",".join('["'+k+'"]="'+v+'"' for k,v in table.items())
    extra = anonymous_cache(keys[0],cache["table"]) if cache else ""
    return ('local keys={'+init+'}\nlocal host="'+host+'"\nlocal system='+str(system).lower()+'\n'+extra+r"""
local strip={"x-envoy-retry-on","x-envoy-retry-grpc-on","x-envoy-max-retries","x-envoy-hedge-on-per-try-timeout","x-envoy-upstream-rq-timeout-ms","x-envoy-upstream-rq-per-try-timeout-ms","x-envoy-expected-rq-timeout-ms","x-envoy-original-path","x-forwarded-host","x-forwarded-for"}
local auth={}
for key,token in pairs(keys) do auth[key]={"Bearer "..key,"Bearer "..token} end
local function deny(h,s) h:respond({[":status"]=s,["cache-control"]="no-store"},"") end
function envoy_on_request(h)
 local hdr=h:headers()
 local authority=hdr:get(":authority") or ""
 if authority~=host then authority=authority:lower():gsub(":%d+$","") end
 if authority~=host then return deny(h,"421") end
 local url=hdr:get(":path") or ""
 local cut=url:find("?",1,true)
 local path=cut and url:sub(1,cut-1) or url
 local lower=path:lower()
 if lower:find("^/realtime/v1/api/tenants") or lower:find("^/realtime/v1/api/openapi") then return deny(h,"403") end
 if lower:find("^/functions/v1/_internal") then return deny(h,"404") end
 local bg=path:find("^/functions/v1/bgsgs/")
 if lower=="/functions/v1/bgsgs" or lower:find("^/functions/v1/bgsgs/") then
  if not system or not bg or lower:find("/internal/") or lower:find("/internal$") or path:find("%%") then return deny(h,"404") end
 end
 for _,name in ipairs(strip) do hdr:remove(name) end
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
 if cut and url:find("apikey=",cut+1,true) then
  local found=nil
  for v in ("&"..url:sub(cut+1)):gmatch("&apikey=([^&]*)") do
   if found or (key and key~=v) then return deny(h,"401") end
   found=v
  end
  key=key or found
 end
 local jwt=keys[key]
 if not jwt then return deny(h,"401") end
 if system and bg and hdr:get(":method")~="POST" then return deny(h,"405") end
 local bearer=hdr:get("authorization")
 if not bearer or bearer=="" or bearer==auth[key][1] then hdr:replace("authorization",auth[key][2]) end
 hdr:replace("apikey",jwt)
 if cached and cached(h,hdr,url,key) then return end
 if path:find("^/storage/v1/") then
  hdr:replace("x-forwarded-prefix","/storage/v1")
  if path:find("^/storage/v1/upload/resumable") and hdr:get(":method")=="POST" then
   h:streamInfo():dynamicMetadata():set("sbi.storage","tus",true)
  end
 end
end
function envoy_on_response(h)
 local hdr=h:headers()
 local location=hdr:get("location")
 if location and hdr:get(":status")=="201" and h:streamInfo():dynamicMetadata():get("sbi.storage") then
  local tail=location:match("^https?://[^/]+/storage/v1(/upload/resumable/.*)$")
             or location:match("^https?://[^/]+(/upload/resumable/.*)$")
  if tail and (tail:match("^/upload/resumable/[%w_%-]+$") or tail:match("^/upload/resumable/sign/[%w_%-]+$")) then
   hdr:replace("location","https://"..host.."/storage/v1"..tail)
  end
 end
end
""")


def configuration(host,slot,keys,addresses,opaque=None,cache=None,base=BASE):
    contract(host,addresses,cache)
    require(slot in ("a","b") and len(keys)==2)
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
    manager["http_filters"]=[http("lua","Lua",default_source_code=dict(inline_string=policy(host,keys,opaque,system,cache))),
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
    if cache:
        clusters.append(dict(name="shared-read",type="STATIC",connect_timeout="1s",
                         load_assignment=dict(cluster_name="shared-read",endpoints=[dict(lb_endpoints=[
                             dict(endpoint=dict(address=dict(socket_address=dict(address="127.0.0.1",port_value=8080))))])])))
    bootstrap["static_resources"]=dict(listeners=[listener],clusters=clusters)
    return bundle.encode(bootstrap)


def opaque_keys(raw):
    """Recover only the two pairs emitted by our own Auth gateway renderer."""
    if raw==v3_auth_gateway.rules(None):
        return None
    pairs=re.findall(rb'if \(\$sbi_key = "([^"]+)"\) \{ set \$sbi_valid 1; set \$sbi_forward_key "([^"]+)"; \}',raw)
    require(len(pairs)==2)
    block=dict(supabasePublishableKey=pairs[0][0].decode("ascii"),anonKeyAsymmetric=pairs[0][1].decode("ascii"),
               supabaseSecretKey=pairs[1][0].decode("ascii"),serviceRoleKeyAsymmetric=pairs[1][1].decode("ascii"))
    require(hmac.compare_digest(v3_auth_gateway.rules(block),raw))
    return block


def write_candidate(directory,configs,plan,confirm):
    """No certificate export, API writes, network listeners or traffic switch."""
    require(hmac.compare_digest(plan["sha256"],confirm) and set(configs)=={"a","b"})
    require(directory.is_absolute() and directory.resolve()==directory and not directory.is_symlink())
    parent=directory.parent.lstat()
    require(stat.S_ISDIR(parent.st_mode) and parent.st_uid==os.geteuid() and not parent.st_mode & 0o077)
    require({k:hashlib.sha256(data).hexdigest() for k,data in configs.items()}==plan["configs"])
    directory.mkdir(mode=0o700)
    # Only a completed directory contains the receipt. Never replace an
    # operator's previous output, including an incomplete earlier export.
    for name,data in [("envoy-"+k+".json",configs[k]) for k in ("a","b")]+[("receipt.json",bundle.encode(plan))]:
        fd=os.open(directory/name,os.O_WRONLY|os.O_CREAT|os.O_EXCL|os.O_NOFOLLOW,0o600)
        with os.fdopen(fd,"wb") as stream:
            stream.write(data)
            stream.flush()
            os.fsync(stream.fileno())
    fd=os.open(directory,os.O_RDONLY|os.O_DIRECTORY|os.O_NOFOLLOW)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def audit(args,*,directory=None,confirm=None):
    """Only the optional, explicitly confirmed export writes secret-bearing files."""
    import base64
    import checkpoint
    import cluster_join
    import project_starter
    import standard_entry
    import starter_evolve
    import v3_recovery
    require((directory is None)==(confirm is None))
    call,nodes,_ = cluster_join._cluster(args)
    root = checkpoint.snapshot(project_starter._state(args))
    host,_,table,_ = project_starter.entry_binding(args,root)
    layout = root["evolution"]["ha"]["identity"]
    require(standard_entry.managed(call,root) and root["evolution"]["phase"]=="complete")
    starter_evolve.guard(call,layout,args.operation)
    starter_evolve.live_witness(call,layout)
    state = project_starter.status(args,call,nodes)
    require(state["phase"]=="protected" and state["automatic"] and state["synchronous"])
    source=v3_recovery.source(call,root["evolution"]["ha"])
    require(v3_recovery.bind(source)==v3_recovery.bind(root))
    v3_recovery.verify_bound_writer(call,source)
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
    mapped=opaque_keys(opaque)
    configs,pins={},{}
    def pin(kind,name):
        obj=gateway.owned(call,root,kind,name)
        meta=obj["metadata"]
        require(meta["uid"] and meta["resourceVersion"] and not meta.get("ownerReferences"))
        return [meta["uid"],meta["resourceVersion"]],obj
    for role in addresses:
        name=root["name"]+"-"+("sys-bgsgs" if role=="system-bgsgs" else role)
        pins["service/"+name],_=pin("service",name)
    for slot in ("a","b"):
        name = root["name"]+"-gateway-"+slot
        pins["secret/"+name],secret=pin("secret",name)
        data=secret["data"]
        pins["deployment/"+name],deploy=pin("deployment",name)
        template = deploy["spec"]["template"]
        require(template["metadata"]["annotations"][gateway.REV]==hashlib.sha256(json.dumps(data,sort_keys=True).encode()).hexdigest())
        status = deploy["status"]
        require(status["observedGeneration"]==deploy["metadata"]["generation"]
                and all(status.get(field)==1 for field in ("updatedReplicas","readyReplicas","replicas","availableReplicas")))
        require(base64.b64decode(data["nginx.conf"],validate=True) in
                (gateway.configuration(host,slot,keys,addresses,cache,tus=enabled) for enabled in (True,False)))
        require(base64.b64decode(data["opaque.conf"],validate=True)==opaque)
        gateway.verify_tls(host,base64.b64decode(data["tls.crt"],validate=True),base64.b64decode(data["tls.key"],validate=True))
        configs[slot]=configuration(host,slot,keys,addresses,mapped,cache)
    require(gateway.upstreams(call,root)==addresses and gateway.legacy_keys(call,root)==keys)
    require(all(pin(*name.split("/"))[0]==value for name,value in pins.items()))
    require(checkpoint.snapshot(project_starter._state(args))==root)
    plan=dict(release=runtime_catalog.catalog()[0]["selected"],current="nginx",candidate=IMAGE,
              contract=contract(host,addresses,cache),trafficSwitch=False,binding=v3_recovery.bind(root),
              resources=pins,configs={k:hashlib.sha256(data).hexdigest() for k,data in configs.items()})
    plan["sha256"]=hashlib.sha256(bundle.encode(plan)).hexdigest()
    if directory is not None:
        write_candidate(directory,configs,plan,confirm)
    return plan


if __name__=="__main__":
    import checkpoint
    import project_starter
    from argparse import ArgumentParser, Namespace
    parser=ArgumentParser(description=__doc__,allow_abbrev=False)
    group=parser.add_mutually_exclusive_group(required=True)
    group.add_argument("--audit",action="store_true")
    group.add_argument("--render",metavar="AUDIT_SHA256")
    parser.add_argument("--output",type=Path)
    cli=parser.parse_args()
    require(bool(cli.render)==bool(cli.output))
    args = Namespace(kubeconfig="/etc/rancher/k3s/k3s.yaml",**{
        k:os.environ["SBI_JOIN_"+k.upper()] for k in
        ("cluster","namespace","namespace_uid","operation","project","server")})
    with checkpoint.runtime_reader(project_starter._state(args)):
        print(json.dumps(audit(args,directory=cli.output,confirm=cli.render),sort_keys=True))
