// Appended to storage_recovery.cjs only inside a disposable Storage pod.
const input = JSON.parse(require("fs").readFileSync(0, "utf8"))
const env = process.env
const live = { endpoint: env.GLOBAL_S3_ENDPOINT, region: env.REGION, forcePathStyle: true }
const bucket = env.GLOBAL_S3_BUCKET, vault = "shop-vault", target = "shop-restored"
const payload = Buffer.from([13, 42, 0, 99])
async function drill() {
  assert.equal(bucket, "shared-objects")
  if (input.action === "prepare") {
    const client = new S.S3Client(live)
    for (const Bucket of [bucket, vault, target]) {
      if (Bucket !== bucket) await client.send(new S.CreateBucketCommand({Bucket}))
      await client.send(new S.PutBucketVersioningCommand({Bucket, VersioningConfiguration:{Status:"Enabled"}}))
      await versioned(client, Bucket)
    }
    const url = "http://"+input.host+":5000"
    async function post(path, body) {
      const res = await fetch(url+path, {method:"POST", body, headers:{
        Authorization:"Bearer "+env.SERVICE_KEY,
        "Content-Type":Buffer.isBuffer(body) ? "application/octet-stream" : "application/json"
      }})
      assert(res.ok, path+" "+res.status)
    }
    const name = "bgsgs-player-files"
    await post("/bucket", JSON.stringify({id:name,name}))
    await post("/object/"+name+"/"+input.path, payload)
    return {uploaded:true}
  }
  if (input.action === "archive") {
    const [project,environment,player] = input.path.split("/")
    const ref = {project,environment,player,path:input.path,version:input.version,bytes:payload.length,sha:hash(payload)}
    return execute({action:"archive",live,history:live,document:{
      ...input.point,tenant:env.TENANT_ID,bucket,vault,refs:[ref]
    }})
  }
  assert.equal(input.action,"stage")
  const document = input.receipt
  assert.equal(document.refs[0].version,input.version)
  assert.equal(document.refs[0].path,input.path)
  assert.equal((await execute({action:"verify",history:live,document})).verified,1)
  return execute({action:"stage",live,history:live,document,target})
}
drill().then(x=>console.log(JSON.stringify(x))).catch(e=>{console.error(e.name,e.message);process.exit(1)})
