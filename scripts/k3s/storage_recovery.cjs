// Operator-only S3 recovery. Input via stdin, never put credentials in process arguments.
// Run in the Storage image's /app directory with @aws-sdk/client-s3.
const S = require("@aws-sdk/client-s3"),
  assert = require("node:assert/strict");
const { createHash } = require("node:crypto");
const hash = (b) => createHash("sha256").update(b).digest("hex");
const uuid = /^[a-f0-9]{8}-(?:[a-f0-9]{4}-){3}[a-f0-9]{12}$/;
function validate(d) {
  for (const id of [d.bucket, d.vault, d.tenant])
    assert.match(id, /^[a-z0-9][a-z0-9.-]{0,62}$/);
  assert.notEqual(d.vault, d.bucket);
  assert.match(d.system, /^[0-9]{10,20}$/);
  assert.match(d.manifest, /^[a-f0-9]{64}$/);
  assert.match(d.at, /^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{6}Z$/);
  assert(Array.isArray(d.refs));
  const seen = new Set();
  for (const r of d.refs) {
    for (const id of [r.project, r.player, r.version, r.path.split("/")[3]])
      assert.match(id, uuid);
    assert.match(r.environment, /^[a-z][a-z0-9_-]{0,23}$/);
    assert.equal(
      r.path,
      r.project +
        "/" +
        r.environment +
        "/" +
        r.player +
        "/" +
        r.path.split("/")[3],
    );
    assert(!seen.has(r.path));
    seen.add(r.path);
    assert.match(r.sha, /^[a-f0-9]{64}$/);
    assert(Number.isSafeInteger(r.bytes) && r.bytes >= 0 && r.bytes <= 1048576);
  }
}
const key = (d, r) =>
  [d.tenant, "bgsgs-player-files", r.path, r.version].join("/");
const archived = (d, r) => [d.system, d.bucket, key(d, r), r.sha].join("/");
async function versioned(c, Bucket) {
  assert.equal(
    (await c.send(new S.GetBucketVersioningCommand({ Bucket }))).Status,
    "Enabled",
  );
}
async function get(c, Bucket, Key, r, VersionId) {
  const v = await c.send(new S.GetObjectCommand({ Bucket, Key, VersionId }));
  if (v.ContentLength !== r.bytes) {
    v.Body.destroy();
    throw Error("SIZE_MISMATCH");
  }
  const bytes = Buffer.from(await v.Body.transformToByteArray());
  assert.equal(hash(bytes), r.sha);
  assert(v.VersionId && v.VersionId !== "null");
  if (VersionId) assert.equal(v.VersionId, VersionId);
  return { bytes, id: v.VersionId, type: v.ContentType, metadata: v.Metadata };
}
async function insert(c, Bucket, Key, r, source) {
  let id;
  try {
    const result = await c.send(
      new S.PutObjectCommand({
        Bucket,
        Key,
        IfNoneMatch: "*",
        Body: source.bytes,
        ContentType: source.type,
        Metadata: source.metadata,
      }),
    );
    id = result.VersionId;
  } catch (e) {
    if (e.$metadata?.httpStatusCode !== 412) throw e;
  }
  const saved = await get(c, Bucket, Key, r, id);
  return { id: saved.id, created: !!id };
}
async function find(c, d, r) {
  const Key = key(d, r);
  // The exact physical key contains Storage's immutable UUID. A later delete
  // marker or overwrite must not select a different logical file.
  let KeyMarker, VersionIdMarker;
  for (;;) {
    const page = await c.send(
      new S.ListObjectVersionsCommand({
        Bucket: d.bucket,
        Prefix: Key,
        KeyMarker,
        VersionIdMarker,
      }),
    );
    for (const row of page.Versions || []) {
      if (row.Key !== Key || row.Size !== r.bytes) continue;
      try {
        return await get(c, d.bucket, Key, r, row.VersionId);
      } catch (e) {
        if (e.code !== "ERR_ASSERTION") throw e;
      }
    }
    if (!page.IsTruncated) break;
    assert(
      page.NextKeyMarker &&
        (page.NextKeyMarker !== KeyMarker ||
          page.NextVersionIdMarker !== VersionIdMarker),
    );
    KeyMarker = page.NextKeyMarker;
    VersionIdMarker = page.NextVersionIdMarker;
  }
  throw Error("NO_MATCHING_VERSION");
}
async function execute({
  action,
  live,
  history,
  document: d,
  lab,
  project,
  environment,
  target,
}) {
  validate(d);
  function client(spec) {
    const u = new URL(spec.endpoint);
    assert(
      u.protocol === "https:" ||
        (lab === true &&
          ["http://live:9000/", "http://history:9000/"].includes(u.href)),
    );
    assert(!u.username && !u.password && !u.search && !u.hash);
    return new S.S3Client({
      region: spec.region,
      endpoint: spec.endpoint,
      credentials: spec.credentials,
      forcePathStyle: spec.forcePathStyle === true,
      maxAttempts: 3,
    });
  }
  const vault = client(history);
  await versioned(vault, d.vault);
  if (action === "archive") {
    const c = client(live);
    await versioned(c, d.bucket);
    const refs = [];
    for (const r of d.refs) {
      const original = await find(c, d, r);
      const stored = await insert(vault, d.vault, archived(d, r), r, original);
      refs.push({ ...r, sourceId: original.id, backupId: stored.id });
    }
    return { ...d, refs };
  }
  assert(["verify", "stage", "repair"].includes(action));
  let refs = d.refs;
  if (action === "repair") {
    assert.match(project, uuid);
    assert.match(environment, /^[a-z][a-z0-9_-]{0,23}$/);
    refs = refs.filter(
      (r) => r.project === project && r.environment === environment,
    );
    assert(refs.length > 0);
  }
  const load = (r) => {
    assert(
      typeof r.backupId === "string" &&
        r.backupId.length > 0 &&
        r.backupId !== "null",
    );
    return get(vault, d.vault, archived(d, r), r, r.backupId);
  };
  // Validate the entire selection before writing anything. Never overwrite live data.
  for (const r of refs) await load(r);
  if (action === "verify") return { verified: refs.length };
  const c = client(live);
  const bucket = action === "stage" ? target : d.bucket;
  if (action === "stage") {
    assert.match(target, /^[a-z0-9][a-z0-9.-]{2,62}$/);
    assert(![d.vault, d.bucket].includes(target));
  }
  await versioned(c, bucket);
  let created = 0;
  for (const r of refs) {
    const result = await insert(c, bucket, key(d, r), r, await load(r));
    if (result.created) created++;
  }
  return { verified: refs.length, created };
}
module.exports = { validate, execute };
if (require.main === module || !process.argv[1]) {
  (async () => {
    let input = "";
    for await (const chunk of process.stdin) input += chunk;
    console.log(JSON.stringify(await execute(JSON.parse(input))));
  })().catch((e) => {
    console.error(
      "Storage recovery rejected",
      e.name,
      e.code || e.$metadata?.httpStatusCode || "",
    );
    process.exitCode = 1;
  });
}
