// Two invocations share a logical user's cursor across the controller's fault.
// Keep each subscription open until its seat loses admission.
const { Client } = require('/app/node_modules/pg')
const WebSocket = require('/app/node_modules/ws')
const { setTimeout: pause } = require('node:timers/promises')
const { createHmac } = require('node:crypto')
const assert = require('node:assert/strict')
const [, , host, port] = process.argv
const first = host === 'rt-a'
const owner = '00000000-0000-4000-8000-000000000001'
const other = '00000000-0000-4000-8000-000000000002'
let stage = 'arguments'

function token(role, sub) {
  const encode = v => Buffer.from(JSON.stringify(v)).toString('base64url')
  const now = Number(process.env.JWT_START)
  const payload = { role, sub, iss: 'supabase', aud: role, iat: now, exp: now + 3600 }
  const data = encode({ alg: 'HS256', typ: 'JWT' }) + '.' + encode(payload)
  return data + '.' + createHmac('sha256', process.env.API_JWT_SECRET).update(data).digest('base64url')
}

async function readSince(db, sub, cursor) {
  await db.query('BEGIN READ ONLY')
  try {
    await db.query('SET LOCAL ROLE authenticated')
    await db.query("SELECT set_config('request.jwt.claims', $1, true)", [JSON.stringify({ role: 'authenticated', sub })])
    const r = await db.query('SELECT id FROM public.events WHERE id > $1 ORDER BY id', [cursor])
    return r.rows.map(row => row.id)
  } finally {
    await db.query('ROLLBACK')
  }
}

async function ready(anon) {
  let stable = 0
  for (let attempt = 0; attempt < 100; attempt++) {
    try {
      const res = await fetch('http://' + host + ':4000/api/tenants/realtime-dev/health', {
        headers: { Authorization: 'Bearer ' + anon }, signal: AbortSignal.timeout(1500)
      })
      await res.text()
      stable = res.ok ? stable + 1 : 0
      if (stable >= 7) return
    } catch { stable = 0 }
    await pause(300)
  }
  throw Error()
}

async function subscribe(db, anon) {
  stage = 'websocket'
  const jwt = token('authenticated', owner)
  const ws = new WebSocket('ws://' + host + ':4000/socket/websocket?vsn=1.0.0&apikey=' + anon, {
    headers: { Host: 'realtime-dev.supabase-realtime:4000', Authorization: 'Bearer ' + jwt },
    handshakeTimeout: 5000
  })
  const received = []
  let subscribed = false
  let failed = false
  ws.on('error', () => { failed = true })
  ws.on('close', () => { failed = true })
  ws.on('open', () => {
    stage = 'join'
    const config = { broadcast: { ack: false, self: false }, presence: { key: '' },
      postgres_changes: [{ event: 'INSERT', schema: 'public', table: 'events' }] }
    ws.send(JSON.stringify({ topic: 'realtime:joint', event: 'phx_join',
      payload: { config, access_token: jwt }, ref: '1', join_ref: '1' }))
  })
  ws.on('message', raw => {
    const { event, payload } = JSON.parse(raw.toString())
    if (event === 'phx_reply') {
      if (payload.status !== 'ok') failed = true
      else stage = 'Postgres Changes'
    }
    if (event === 'system' && payload.extension === 'postgres_changes') {
      if (payload.status === 'ok') subscribed = true
      else failed = true
    }
    if (event === 'postgres_changes') received.push(payload.data.record)
  })
  try {
    for (let n = 0; n < 200 && !failed && !subscribed; n++) await pause(100)
    assert(subscribed && !failed)
    if (!first) {
      stage = 'gap RLS'
      assert.deepEqual(await readSince(db, owner, 11), [15])
      assert.deepEqual(await readSince(db, other, 11), [])
    }
    const base = first ? 10 : 20
    stage = 'commit'
    await db.query('INSERT INTO public.events VALUES ($1,$2),($3,$4)', [base, other, base + 1, owner])
    stage = 'delivery'
    for (let n = 0; n < 150 && !failed && !received.length; n++) await pause(100)
    await pause(500)
    assert(!failed)
    assert.deepEqual(received, [{ id: base + 1, owner_id: owner }])
    stage = 'reconciliation'
    assert.deepEqual(await readSince(db, owner, 0), first ? [11] : [11, 15, 21])
    assert.deepEqual(await readSince(db, other, 0), first ? [10] : [10, 20])
    // Keep only the subscriber connected. A crash of the SQL injector's
    // backend must not terminate Node before the WebSocket close is observed.
    await db.end()
    assert.equal(ws.readyState, WebSocket.OPEN)
    stage = 'revocation'
    const closed = new Promise(resolve => ws.once('close', resolve))
    require('node:fs').writeFileSync('/tmp/' + host + '.ready', 'ready', {flag: 'wx'})
    await closed
    assert.equal(received.length, 1)
    return { host, disconnectedByServer: true, delivered: base + 1, otherUserHidden: true, gapReconciled: !first }
  } finally {
    ws.terminate()
  }
}

async function main() {
  assert(first ? port === '6401' : host === 'rt-b' && port === '6402')
  const anon = process.env.ANON_KEY || token('anon')
  const db = new Client({ user: 'lab_client', host: first ? 'pg-a' : 'pg-b', port: Number(port), database: 'postgres',
    ssl: { ca: require("node:fs").readFileSync("/tmp/pg-ca.crt"), rejectUnauthorized: true },
    connectionTimeoutMillis: 5000, query_timeout: 8000 })
  stage = 'writer'
  await db.connect()
  const row = (await db.query("SELECT pg_is_in_recovery() AS standby,inet_server_port() AS target,ssl FROM pg_stat_ssl WHERE pid=pg_backend_pid()")).rows[0]
  assert.deepEqual(row, { standby: false, target: process.argv[4] === 'whole-node' ? 5432 : Number(port) - 1000, ssl: true })
  if (!first) {
    stage = 'gap write'
    await db.query('INSERT INTO public.events VALUES (15,$1)', [owner])
  }
  stage = 'tenant readiness'
  await ready(anon)
  return await subscribe(db, anon)

}

function finish(result, code) {
  process.stdout.write(JSON.stringify(result) + '\n', () => process.exit(code))
}
setTimeout(() => finish({ failed: stage + ' timeout' }, 1), 75000)
main().then(result => finish(result, 0)).catch(e => {
  finish({ failed: stage, sqlstate: /^[0-9A-Z]{5}$/.test(e.code) ? e.code : undefined }, 1)
})
