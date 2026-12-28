// Read-only, embedded in the verified Provisioner and executed in the current
// Storage container. No credential, bucket path or SQL row is an argument.
const { S3Client, GetObjectCommand } = require("@aws-sdk/client-s3")
const { createHash } = require("node:crypto")
const { once } = require("node:events")
const assert = require("node:assert/strict")
const hash = s => createHash("sha256").update(s).digest("hex")

async function run() {
  const chunks = []
  for await (const part of process.stdin) chunks.push(part)
  const { binding: b, rows } = JSON.parse(Buffer.concat(chunks))
  const env = process.env
  assert.equal(env.STORAGE_BACKEND, "s3")
  assert.equal(env.TENANT_ID, b.tenant)
  assert.equal(env.GLOBAL_S3_BUCKET, b.bucket)
  assert.equal(env.GLOBAL_S3_ENDPOINT, b.endpoint)
  assert.equal(env.REGION, "auto")
  assert.equal(env.GLOBAL_S3_FORCE_PATH_STYLE, "true")
  assert.equal(hash(env.AWS_ACCESS_KEY_ID), b.access)
  assert.equal(hash(env.AWS_SECRET_ACCESS_KEY), b.secret)
  assert.match(b.endpoint, /^https:\/\/[0-9a-f]{32}\.r2\.cloudflarestorage\.com$/)
  const client = new S3Client({ endpoint:b.endpoint, region:"auto", forcePathStyle:true,
    credentials: { accessKeyId:env.AWS_ACCESS_KEY_ID, secretAccessKey:env.AWS_SECRET_ACCESS_KEY },
    maxAttempts:2 })
  try {
    for (const r of rows) {
      const Key = [b.tenant,r.Bucket,r.Name,r.Version].join("/")
      const o = await client.send(new GetObjectCommand({Bucket:b.bucket,Key,IfMatch:r.ETag}))
      assert.equal(o.ETag,r.ETag)
      assert.equal(o.ContentLength,r.Size)
      assert.equal(o.ContentType,r.MIME)
      assert.equal(o.CacheControl||"",r.Cache)
      assert.equal(o.ContentEncoding||"",r.Encoding)
      assert(!o.ContentDisposition && !o.ContentLanguage && !o.Expires && !Object.keys(o.Metadata||{}).length)
      let size = 0
      for await (const part of o.Body) {
        size += part.length
        assert(size <= r.Size)
        if (!process.stdout.write(part)) await once(process.stdout,"drain")
      }
      assert.equal(size,r.Size)
    }
  } finally { client.destroy() }
}

run().catch(() => { process.exitCode = 1 })
