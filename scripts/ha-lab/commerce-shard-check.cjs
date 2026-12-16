const assert = require('node:assert/strict')
const {createHmac,randomUUID} = require('node:crypto')
const user = randomUUID()
function bearer(sub) {
  const encode = x => Buffer.from(JSON.stringify(x)).toString('base64url')
  const data = encode({alg:'HS256',typ:'JWT'})+'.'+encode({role:'authenticated',sub,exp:Math.floor(Date.now()/1000)+300})
  return 'Bearer '+data+'.'+createHmac('sha256',process.env.JWT).update(data).digest('base64url')
}
async function request(i, path, body, status=200, sub=user) {
  const res = await fetch('http://api'+i+':3000/'+path,{
    method:body?'POST':'GET',headers:{authorization:bearer(sub),'content-type':'application/json'},
    body:body?JSON.stringify(body):undefined,signal:AbortSignal.timeout(6000)
  })
  const value=await res.json()
  assert.equal(res.status,status,JSON.stringify(value).slice(0,300))
  return value
}
async function main() {
  const orders='sbi_orders?order=placed_at.desc&limit=10'
  const ids=[randomUUID(),randomUUID(),randomUUID()]
  for(let i=0;i<3;i++){
    const sku=42+i
    const body={sku,oid:ids[i]}
    const receipt='rpc/sbi_receipt?sku='+sku+'&oid='+body.oid
    assert.equal(await request(i,receipt),false)
    const out=await Promise.all(Array.from({length:8},(_,j)=>request(j%3,'rpc/sbi_buy',body)))
    assert(out.every(id=>id===body.oid))
    assert.equal(await request((i+1)%3,receipt),true)
    assert.equal(await request((i+2)%3,receipt,undefined,200,randomUUID()),false)
    assert.equal(await request(i,'rpc/sbi_receipt?sku='+(sku+1)+'&oid='+body.oid),false)
    await request(i,'rpc/sbi_buy',{sku:sku+1,oid:body.oid},409)
    await request(i,'rpc/sbi_buy',body,409,randomUUID())
    const rows=await request((i+2)%3,'sbi_products?category=eq.'+sku+'&order=id&limit=12&offset=0')
    assert.equal(rows.length,12)
    assert.equal(rows[0].id,sku)
    assert.equal(rows[0].stock,99999)
  }
  for(let i=0;i<3;i++){
    const rows=await request(i,orders)
    assert.deepEqual(rows.map(x=>x.id).sort(),[...ids].sort())
    assert(rows.every(x=>x.customer===user))
    assert.deepEqual(await request(i,orders,undefined,200,randomUUID()),[])
  }
  console.log('Three writers: 24 concurrent submissions, 3 unique orders; conflicts and isolation passed')
}
main().catch(err=>{console.error(err);process.exitCode=1})
