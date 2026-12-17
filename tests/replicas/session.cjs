// Exercise the real Postgres protocol through both Supavisor listeners and
// subscribe to Postgres Changes with a GoTrue-issued access token.
const { Client } = require('/app/node_modules/pg')
const WebSocket = require('/app/node_modules/ws')
const { setTimeout: pause } = require('node:timers/promises')
const { a, b } = JSON.parse(require('node:fs').readFileSync('/tmp/session.json', 'utf8'))
const [, , mode, host, pool, offset] = process.argv
let step = 'starting'
const timer = setTimeout(() => finish({ failed: step + ' timeout' }), 55000)

function finish(value) {
  clearTimeout(timer)
  process.stdout.write(JSON.stringify(value), () => process.exit(0))
}

async function connection(server, port, check) {
  const db = new Client({ user: 'postgres.lab', host: server, database: 'postgres', port,
    password: process.env.PGPASSWORD, connectionTimeoutMillis: 7000, query_timeout: 8000 })
  step = server + ' connect ' + port
  try {
    await db.connect()
    step = server + ' query ' + port
    await check(db)
  } finally { await db.end() }
}

async function write(db, id, subject) {
  await db.query('INSERT INTO public.receipts(id,amount,owner_id) VALUES ($1,$2,$3)', [id, id * 3, subject])
}

async function subscription() {
  const base = Number(offset)
  let ready = false
  const received = []
  const url = 'ws://' + host + ':4000/socket/websocket?vsn=1.0.0&apikey=' + process.env.ANON
  const topic = 'realtime:lab'
  step = host + ' websocket'
  const ws = new WebSocket(url, { headers: { Host: 'realtime-dev.supabase-realtime:4000',
    Authorization: 'Bearer ' + a.token }, handshakeTimeout: 5000 })
  let failed = false
  ws.on('unexpected-response', (_, response) => {
    step = host + ' upgrade HTTP ' + response.statusCode
    response.resume()
    failed = true
  })
  ws.on('error', error => {
    if (!failed && /^[A-Z0-9_]{2,20}$/.test(error.code)) step += ' ' + error.code
    failed = true
  })
  ws.on('close', () => { failed = true })
  ws.on('open', () => {
    step = host + ' phx_join'
    const config = { broadcast: { ack: false, self: false }, presence: { key: '' },
      postgres_changes: [{ event: 'INSERT', schema: 'public', table: 'receipts' }] }
    ws.send(JSON.stringify({ topic, event: 'phx_join', payload: { config, access_token: a.token }, ref: '1', join_ref: '1' }))
  })
  ws.on('message', data => {
    const { event, payload } = JSON.parse(data.toString())
    if (event === 'phx_reply') {
      if (payload.status !== 'ok') failed = true
      else step = host + ' waiting for Postgres Changes'
    }
    if (event === 'system' && payload.extension === 'postgres_changes') {
      if (payload.status === 'ok') ready = true
      else failed = true
    }
    if (event === 'postgres_changes') received.push(payload.data.record)
  })
  try {
    for (let i = 0; !ready && !failed && i < 200; i++) await pause(100)
    if (!ready || failed) throw Error()
    if (base === 20) {
      step = host + ' missed rows via PostgREST'
      for (const user of [a, b]) {
        const res = await fetch('http://' + (process.env.REST_HOST || 'rest-a') + ':3000/receipts?select=id&id=gt.11', {
          headers: { Authorization: 'Bearer ' + user.token }, signal: AbortSignal.timeout(3000),
        })
        const rows = await res.json()
        if (!res.ok || !Array.isArray(rows) || (user === a
          ? rows.length !== 1 || rows[0].id !== 15 : rows.length !== 0)) throw Error()
      }
    }
    await connection(pool, 6543, async db => {
      await write(db, base, b.id)
      await write(db, base + 1, a.id)
    })
    step = host + ' replication'
    for (let i = 0; !received.length && !failed && i < 150; i++) await pause(100)
    await pause(500)
    if (failed || received.length !== 1 || received[0].id !== base + 1 || received[0].owner_id !== a.id) throw Error()
    return { host, through: pool, delivered: base + 1, otherUserHidden: true }
  } finally { ws.terminate() }
}

async function main() {
  if (mode === 'pool') {
    for (const port of [5432, 6543]) {
      await connection(host, port, async db => {
        const result = await db.query("SELECT current_database() AS name, pg_is_in_recovery() AS standby, inet_server_addr() AS addr")
        const row = result.rows[0]
        if (row.name !== 'postgres' || row.standby !== false || (pool && row.addr !== pool)) throw Error()
      })
    }
    return { host, session: true, transaction: true }
  }
  if (mode === 'ready') {
    step = host + ' tenant readiness'
    // The seeder can itself bind PORT temporarily. Require sustained readiness
    // from the final server process before treating a replacement as available.
    let stable = 0
    for (let i = 0; i < 100; i++) {
      try {
        const r = await fetch('http://' + host + ':4000/api/tenants/realtime-dev/health', {
          headers: { Authorization: 'Bearer ' + process.env.ANON }, signal: AbortSignal.timeout(2000),
        })
        await r.text()
        stable = r.ok ? stable + 1 : 0
        if (stable >= 7) return { ready: true }
        step = host + ' tenant status ' + r.status
      } catch { stable = 0 }
      await pause(300)
    }
    throw Error()
  }
  if (mode === 'gap') {
    await connection(host, 6543, db => write(db, 15, a.id))
    return { written: true }
  }
  if (mode === 'subscribe') return subscription()
  throw Error()
}

main().then(finish).catch(error => finish({ failed: step + ' ' + (/^[A-Z0-9_]{2,20}$/.test(error.code) ? error.code : '') }))
