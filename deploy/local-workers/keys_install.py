"""Apply once after refreshing the controller. Keep the existing legacy verifier."""
from pathlib import Path
gateway=Path('upstream.cfg').read_text()
rules=[]
for role in ('PUBLIC','PRIVATE'):
    rules += [
        '  acl '+role+' req.hdr(apikey) -m str "$'+role+'_API_KEY"',
        '  acl '+role+'_bearer req.hdr(authorization) -m str "Bearer $'+role+'_API_KEY"',
        '  http-request set-header Authorization "Bearer $'+role+'_TOKEN" if '+role+' !{ req.hdr(authorization) -m found }',
        '  http-request set-header Authorization "Bearer $'+role+'_TOKEN" if '+role+' '+role+'_bearer']
rules += ['  http-request deny deny_status 401 if { req.hdr(apikey) -m beg sb_ } !PUBLIC !PRIVATE']
for role in ('PUBLIC','PRIVATE'):
    rules.append('  http-request set-header apikey "$'+role+'_TOKEN" if '+role)
Path('upstream-keys.cfg').write_text(gateway.replace('  use_backend edge','\n'.join(rules)+'\n  use_backend edge'))
p=Path('controller.py')
src=p.read_text()
if "return cluster_keys(req)" not in src:
    src=src.replace("    a=req['action']", "    a=req['action']\n    if a in ('readKey','changeKeys'):return cluster_keys(req)",1)
src=src.replace("'settings-v3'","'settings-v4'")
compile(src,'controller.py','exec')
p.write_text(src)
p=Path('workloads.py')
src=p.read_text()
if 'HA_EDGE_EC_PUBLIC' not in src:
    a=src.index('  if(sig.length!==32')
    b=src.index('  const c=JSON.parse',a)
    src=src[:a]+'''  const h=JSON.parse(decoder.decode(decodePart(header)))
  if((h.typ!==undefined && h.typ!=="JWT") || h.crit!==undefined || h.b64!==undefined) return false
  const data=encoder.encode(header+"."+body)
  if(h.alg==="HS256"){
   if(sig.length!==32 || !await crypto.subtle.verify("HMAC",verifier,sig,data)) return false
  }else if(h.alg==="ES256"){
   const jwk=JSON.parse(Deno.env.get("HA_EDGE_EC_PUBLIC") || "null")
   if(!jwk || h.kid!==jwk.kid || sig.length!==64) return false
   const ec=await crypto.subtle.importKey("jwk",jwk,{name:"ECDSA",namedCurve:"P-256"},false,["verify"])
   if(!await crypto.subtle.verify({name:"ECDSA",hash:"SHA-256"},ec,sig,data)) return false
  }else return false
'''+src[b:]
    src=src.replace('&& c.iss==="supabase-manager"','&& c.iss===(h.alg==="ES256"?"supabase":"supabase-manager")')
    compile(src,'workloads.py','exec')
    p.write_text(src)
