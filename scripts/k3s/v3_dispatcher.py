"""Extend only the V3 dispatcher. Keep the legacy standalone renderer unchanged."""

def with_public_key(source):
    a = source.index('  if(sig.length!==32')
    b = source.index('  const c=JSON.parse', a)
    if source.count('c.iss==="supabase-manager"') != 1:
        raise ValueError("unexpected dispatcher issuer")
    return (source[:a] + '''  const h=JSON.parse(decoder.decode(decodePart(header)))
  if((h.typ!==undefined && h.typ!=="JWT") || h.crit!==undefined || h.b64!==undefined) return false
  const data=encoder.encode(header+"."+body)
  if(h.alg==="HS256"){
   if(sig.length!==32 || !await crypto.subtle.verify("HMAC",verifier,sig,data)) return false
  }else if(h.alg==="ES256"){
   if(typeof h.kid!=="string" || !h.kid || sig.length!==64) return false
   const jwk=["HA_EDGE_EC_PUBLIC","HA_EDGE_EC_PREVIOUS"]
    .map(k=>JSON.parse(Deno.env.get(k)||"{}"))
    .find(k=>k.kty==="EC" && k.crv==="P-256" && k.alg==="ES256" && !k.d && k.kid===h.kid)
   if(!jwk) return false
   const key=await crypto.subtle.importKey("jwk",jwk,{name:"ECDSA",namedCurve:"P-256"},false,["verify"])
   if(!await crypto.subtle.verify({name:"ECDSA",hash:"SHA-256"},key,sig,data)) return false
  }else return false
''' + source[b:]).replace('c.iss==="supabase-manager"', 'c.iss===(h.alg==="ES256"?"supabase":"supabase-manager")')
