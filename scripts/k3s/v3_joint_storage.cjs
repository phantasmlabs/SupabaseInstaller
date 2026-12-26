// Runs in the bound Storage pod. No credentials or object bodies in argv.
const S = require("@aws-sdk/client-s3")
const { createHash } = require("node:crypto")
const check = require("node:assert/strict")
const env = process.env
const hash = data => createHash("sha256").update(data).digest("hex")
const block = 6 * 1024 * 1024
async function run(q) {
  const { action, target, source, item: r } = q
  check.equal(env.GLOBAL_S3_BUCKET, source.bucket)
  check.equal(env.TENANT_ID, source.tenant)
  check.equal(env.GLOBAL_S3_ENDPOINT, source.endpoint)
  check.equal(env.REGION, source.region)
  check.equal(hash(env.AWS_ACCESS_KEY_ID), source.access)
  check.equal(hash(env.AWS_SECRET_ACCESS_KEY), source.secret)
  const url = new URL(source.endpoint)
  // Only a separate local invocation inside the isolated MinIO network namespace.
  // The production driver never accepts a destination endpoint from the request.
  const isolated = process.argv[1] === "docker-drill"
  if (isolated) {
    check(target && source.endpoint === "http://127.0.0.1:9000" && source.bucket === "isolated-source")
  } else {
    check(url.protocol === "https:" && !url.username && !url.password && !url.search && !url.hash)
  }
  const client = new S.S3Client({region:source.region,endpoint:source.endpoint,
    forcePathStyle:env.GLOBAL_S3_FORCE_PATH_STYLE === "true",maxAttempts:2})
  const send = (cmd, args) => {
    const command = new S[cmd+"Command"](args)
    // Keep the precondition on the wire even with SDKs that omit the
    // CompleteMultipartUpload model field. Set it before SigV4 signing.
    if (args.IfNoneMatch === "*") {
      command.middlewareStack.add(next => input => {
        input.request.headers["if-none-match"] = "*"
        return next(input)
      }, {step:"build",name:"requireNewRecoveryObject"})
    }
    return client.send(command)
  }
  const Bucket = target || source.bucket
  if (target) {
    check.match(target,/^sbi-restore-[a-f0-9]{16,40}$/)
    check.notEqual(target,source.bucket)
  }
  if (isolated && action === "initialize") {
    await send("CreateBucket",{Bucket})
    await send("PutBucketVersioning",{Bucket,VersioningConfiguration:{Status:"Enabled"}})
  }
  // Only expose fixed diagnostics to the read-only preflight. Never forward
  // SDK messages (they can include a principal, bucket or signed URL).
  if (action === "inspectSource") {
    check(!target && !isolated)
    try {
      const result = await send("GetBucketVersioning",{Bucket})
      return result.Status === "Enabled" ? {versioned:true} : {issue:"versioning-inactive"}
    } catch (e) {
      if (e.name === "AccessDenied" && e.$metadata?.httpStatusCode === 403) {
        return {issue:"versioning-denied"}
      }
      throw e
    }
  }
  check.equal((await send("GetBucketVersioning",{Bucket})).Status,"Enabled")
  if (isolated && action === "initialize") return {initialized:true}
  if (action === "source") {
    check(!target)
    return {versioned:true}
  }
  if (action === "empty") {
    check(target)
    const page = await send("ListObjectVersions",{Bucket,MaxKeys:1})
    check(!page.IsTruncated && !page.DeleteMarkers?.length && !page.Versions?.length)
    const uploads = await send("ListMultipartUploads",{Bucket,MaxUploads:1})
    check(!uploads.IsTruncated && !uploads.Uploads?.length)
    return {empty:true}
  }
  if (action === "complete") {
    check(target)
    const expected = new Map(q.pairs.map(([bucket,name,v,id])=>[[source.tenant,bucket,name,v].join("/"),id]))
    check.equal(expected.size,q.pairs.length)
    let KeyMarker,VersionIdMarker
    for (;;) {
      const page = await send("ListObjectVersions",{Bucket,KeyMarker,VersionIdMarker})
      check(!page.DeleteMarkers?.length)
      for (const row of page.Versions || []) {
        check(row.IsLatest && expected.has(row.Key))
        check.equal(row.VersionId,expected.get(row.Key))
        expected.delete(row.Key)
      }
      if (!page.IsTruncated) break
      check(page.NextKeyMarker && page.NextKeyMarker !== KeyMarker)
      KeyMarker = page.NextKeyMarker
      VersionIdMarker = page.NextVersionIdMarker
    }
    check.equal(expected.size,0)
    return {verified:q.pairs.length}
  }
  const Key = [source.tenant,r.bucket,r.name,r.version].join("/")
  const args = {Bucket,Key}
  const version = v => {check(v && v !== "null");return v}
  if (action === "head") {
    check(!target)
    const h = await send("HeadObject",args)
    check.equal(h.ContentLength,r.bytes)
    check.equal(h.ETag,r.etag)
    return {id:version(h.VersionId),type:h.ContentType,metadata:h.Metadata || {}}
  }
  if (action === "probeVersion") {
    check(!target)
    // A HEAD of the current object does not prove permission to read its
    // immutable version. Check one byte (or an empty body) before enrollment.
    const obj = await send("GetObject",{...args,VersionId:version(q.id),...(r.bytes ? {Range:"bytes=0-0"} : {})})
    check.equal(obj.VersionId,q.id)
    check.equal(obj.ETag,r.etag)
    check.equal(obj.ContentLength,Math.min(1,r.bytes))
    check.equal((await obj.Body.transformToByteArray()).length,obj.ContentLength)
    return {id:q.id}
  }
  if (action === "read") {
    const start = q.index*block
    const length = Math.min(block,r.bytes-start)
    check(length>0 || (!start && !r.bytes))
    const obj = await send("GetObject",{...args,VersionId:version(q.id),
      ...(r.bytes ? {Range:"bytes="+start+"-"+(start+length-1)} : {})})
    check.equal(obj.VersionId,q.id)
    check.equal(obj.ContentLength,length)
    const data = Buffer.from(await obj.Body.transformToByteArray())
    check.equal(data.length,length)
    return target ? {sha:hash(data)} : {data:data.toString("base64")}
  }
  check(target)
  const headers = {ContentType:r.storage.type,Metadata:r.storage.metadata}
  if (action === "start") {
    const upload = await send("CreateMultipartUpload",{...args,...headers})
    check(upload.UploadId)
    return {upload:upload.UploadId}
  }
  if (action === "finish") {
    const obj = await send("CompleteMultipartUpload",{...args,UploadId:q.upload,
      MultipartUpload:{Parts:q.parts},IfNoneMatch:"*"})
    return {id:version(obj.VersionId)}
  }
  if (action === "abort") {
    await send("AbortMultipartUpload",{...args,UploadId:q.upload})
    return {aborted:true}
  }
  check.equal(action,"write")
  const Body = Buffer.from(q.data,"base64")
  check.equal(hash(Body),q.sha)
  if (!q.upload) {
    const obj = await send("PutObject",{...args,...headers,Body,IfNoneMatch:"*"})
    return {id:version(obj.VersionId)}
  }
  const part = await send("UploadPart",{...args,Body,UploadId:q.upload,PartNumber:q.index+1})
  check(part.ETag)
  return {ETag:part.ETag,PartNumber:q.index+1}
}
;(async()=>{
  let raw = ""
  for await (const chunk of process.stdin) raw += chunk
  console.log(JSON.stringify(await run(JSON.parse(raw))))
})().catch(()=>{console.error("Storage recovery rejected");process.exitCode=1})
