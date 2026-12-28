const S = require("@aws-sdk/client-s3")
const assert = require("node:assert/strict")
const env = process.env
const [phase,ip] = process.argv.slice(1)
const client = new S.S3Client({endpoint:env.GLOBAL_S3_ENDPOINT,region:env.REGION,forcePathStyle:true})
const target = "sbi-restore-"+"a".repeat(16)
async function api(path,body,method="POST") {
  const res = await fetch("http://"+ip+":5000/"+path,{method,headers:{
    Authorization:"Bearer "+env.SERVICE_KEY,"Content-Type":Buffer.isBuffer(body)?"application/octet-stream":"application/json"
  },body})
  assert(res.ok)
  return res
}
async function run(){
  if(phase==="initial"){
    for(const Bucket of [env.GLOBAL_S3_BUCKET,target]){
      await client.send(new S.CreateBucketCommand({Bucket}))
      await client.send(new S.PutBucketVersioningCommand({Bucket,VersioningConfiguration:{Status:"Enabled"}}))
    }
    await api("bucket",JSON.stringify({id:"orders",name:"orders"}))
    await api("object/orders/invoice.bin",Buffer.from("before"))
    await api("object/orders/large.bin",Buffer.alloc(7*1024*1024+13,73))
  }else if(phase==="replace"){
    await api("object/orders/invoice.bin",Buffer.from("after"),"PUT")
  }else{
    const got = await api("object/orders/invoice.bin",undefined,"GET")
    assert.equal(await got.text(),"after")
    const list = await client.send(new S.ListObjectsV2Command({Bucket:target}))
    if(phase==="external") return assert.equal(list.KeyCount,0)
    assert.equal(list.Contents.length,2)
    const row = list.Contents.find(x=>x.Key.includes("/invoice.bin/"))
    assert.equal(await (await client.send(new S.GetObjectCommand({Bucket:target,Key:row.Key}))).Body.transformToString(),"before")
    assert.equal(list.Contents.find(x=>x.Key.includes("/large.bin/")).Size,7*1024*1024+13)
  }
}
run().catch(()=>process.exitCode=1)
