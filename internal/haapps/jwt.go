package haapps

// The runtime cannot download remote modules on this network. Use Web Crypto
// for HS256 verification with the project's own non-extractable key. Never
// select algorithms or keys from untrusted token metadata.
const jwtVerifier = `const encoder = new TextEncoder()
const decoder = new TextDecoder("utf-8",{fatal:true})
async function importVerifier(){
 const secret = Deno.env.get("HA_EDGE_JWT_SECRET")
 if(!secret || !/^[A-Za-z0-9_-]{43}$/.test(secret)) throw new Error("missing verifier")
 return await crypto.subtle.importKey("raw",encoder.encode(secret),
  {name:"HMAC",hash:"SHA-256"},false,["verify"])
}
const verifier = await importVerifier()
function decodePart(raw){
 if(!/^[A-Za-z0-9_-]+$/.test(raw)) throw new Error("invalid encoding")
 const base64 = raw.replaceAll("-","+").replaceAll("_","/")
 const value = atob(base64)
 if(btoa(value).replace(/=+$/,"")!==base64) throw new Error("invalid encoding")
 return Uint8Array.from(value,c=>c.charCodeAt(0))
}
async function authorized(req){
 try {
  const auth = req.headers.get("authorization")
  if(!auth || auth.length>8192 || !/^Bearer /i.test(auth)) return false
  const parts = auth.slice(7).split(".")
  if(parts.length!==3) return false
  const [header,body,signature]=parts
  const sig=decodePart(signature)
  if(sig.length!==32 || !await crypto.subtle.verify("HMAC",verifier,sig,encoder.encode(header+"."+body))) return false
  const h=JSON.parse(decoder.decode(decodePart(header)))
  if(h.alg!=="HS256" || (h.typ!==undefined && h.typ!=="JWT") ||
     h.crit!==undefined || h.b64!==undefined) return false
  const c=JSON.parse(decoder.decode(decodePart(body)))
  const now=Math.floor(Date.now()/1000)
  if(!Number.isSafeInteger(c.exp) || c.exp<=now) return false
  for(const t of [c.iat,c.nbf]){
   if(t!==undefined && (!Number.isSafeInteger(t) || t>now)) return false
  }
  if(c.role==="authenticated"){
   return c.aud==="authenticated" && typeof c.sub==="string" && c.sub.trim().length>0
  }
  return (c.role==="anon" || c.role==="service_role") && c.iss==="supabase-manager"
 } catch { return false }
}
`

const jwtGuard = ` if(!await authorized(req)) return new Response("Unauthorized",{
  status:401,headers:{"www-authenticate":"Bearer","cache-control":"no-store"}
 })
`
