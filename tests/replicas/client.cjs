// Runs only inside the disposable client on the internal test network.
const fs = require('node:fs')
const { setTimeout: wait } = require('node:timers/promises')
const [stage, ...args] = process.argv.slice(2)
const gate = letter => 'gate-' + letter + ':8080/'
const path = '/tmp/session.json'
let step = 'bootstrap'

function check(value, name) {
  if (!value) { step = name; throw Error() }
}

async function request(name, url, token, options = {}, codes = [200]) {
  step = name
  const headers = { ...options.headers }
  if (token) headers.Authorization = 'Bearer ' + token
  const response = await fetch('http://' + url, {
    signal: AbortSignal.timeout(stage === 'load' ? 1000 : 4000), ...options, headers,
  }).catch(() => { throw Object.assign(Error(), { transport: true }) })
  const text = await response.text().catch(() => {
    // A received POST status is authoritative even if draining its body fails.
    if (name === 'submit' || !codes.includes(response.status)) return ''
    throw Object.assign(Error(), { transport: true })
  })
  if (!codes.includes(response.status)) {
    step = name + ' status ' + response.status
    throw Object.assign(Error(), { status: response.status })
  }
  let body
  try { body = JSON.parse(text) } catch { body = text }
  return { body, host: response.headers.get('x-lab-upstream'), status: response.status }
}

function json(body, method = 'POST') {
  return { method, headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) }
}

async function signup(letter) {
  const { body } = await request('signup ' + letter, 'auth-' + letter + ':9999/signup', null,
    json({ email: 'fixture-' + letter + '@example.com', password: process.env.TEST_PASSWORD }))
  check(body.access_token && body.user?.id, 'missing user token')
  return { token: body.access_token, id: body.user.id }
}

async function verifyIdentity(a, b, target) {
  const user = await request('Auth user', target + 'auth/user', a.token)
  check(user.body.id === a.id, 'different subject')
  const route = target + 'rest/receipts?id=eq.1'
  const mine = await request('own row', route, a.token)
  check(mine.body.length === 1 && mine.body[0].owner_id === a.id && mine.body[0].amount === 3, 'missing own row')
  const theirs = await request('other row', route, b.token)
  check(Array.isArray(theirs.body) && theirs.body.length === 0, 'other tenant saw row')
  await request('invalid token', route, 'invalid', {}, [401])
  await request('forged owner', target + 'rest/receipts', b.token, json({ id: 0, amount: 0, owner_id: a.id }), [403])
  return true
}

const bucket = 'private-fixture'
const object = 'object/' + bucket + '/one.txt'
async function store(a, b, phase) {
  const backend = letter => 'storage-' + letter + ':5000/'
  const write = (url, body) => request('upload ' + phase, url + object, a.token, {
    method: 'POST', headers: { 'Content-Type': 'text/plain', 'x-upsert': 'true' }, body,
  }, [200, 201])
  async function read(url, expected) {
    const value = await request('read ' + phase, url + object, a.token)
    check(value.body === expected, 'stale object ' + phase)
    await request('other user object', url + object, b.token, {}, [400, 403, 404])
  }
  if (phase === 'create') {
    await request('bucket', backend('a') + 'bucket', process.env.SVC,
      json({ id: bucket, name: bucket, public: false }), [200, 201])
    await write(backend('a'), 'version-one')
    await read(backend('b'), 'version-one')
    await write(backend('b'), 'version-two')
    await read(backend('a'), 'version-two')
  } else if (phase === 'loss') {
    await read(gate('b') + 'storage/', 'version-two')
    await write(gate('b') + 'storage/', 'version-three')
    await read(gate('b') + 'storage/', 'version-three')
  } else {
    await read(backend('a'), 'version-three')
    await request('delete object', backend('a') + 'object/' + bucket, a.token,
      json({ prefixes: ['one.txt'] }, 'DELETE'))
    await request('deleted object', backend('b') + object, a.token, {}, [400, 404])
  }
  return true
}

// Every POST must be reconciled with the same ID under the original user's RLS.
// A second POST is permitted only after an ambiguous result and a successful
// empty read. A failed GET always leaves the client in the confirmation phase.
async function load(a, name, start, count, gates, concurrency, paceMs, files = fs, sleep = wait) {
  const started = performance.now()
  const latencies = [], peers = new Set(), confirmed = []
  const unavailable = new Map()
  // Legacy retries counts transient request failures. Method-specific retries
  // count actual repeated submissions or reads, excluding the first check of each POST.
  const metrics = { retries: 0, conflicts: 0, failures: {}, postAttempts: 0, getAttempts: 0,
    postRetries: 0, getRetries: 0, postFailures: {}, getFailures: {}, recoveredWithoutRepost: 0,
    confirmedConflicts: 0, retryWaitMs: 0 }
  let next = 0, failed, journal
  function stop(reason) {
    failed ??= reason
    return false
  }
  async function backoff(n) {
    const begin = performance.now()
    await sleep(100 * n)
    metrics.retryWaitMs += performance.now() - begin
  }
  async function confirm(id) {
    let pending, attempts = 0, failures = 0, repeatRead = false
    const data = json({ id, amount: id * 3 })
    while (!failed) {
      const live = [...gates].filter(k => !(unavailable.get(k) > performance.now()))
      const candidates = live.length ? live : gates
      const key = candidates[(id + failures) % candidates.length]
      const target = gate(key) + 'rest/receipts'
      const post = pending === undefined
      if (post) {
        metrics.postAttempts++
        attempts++
        if (attempts > 1) metrics.postRetries++
      } else {
        metrics.getAttempts++
        if (repeatRead) metrics.getRetries++
      }
      let response
      try {
        response = post
          ? await request('submit', target, a.token, data, [201, 409])
          : await request('confirm', target + '?id=eq.' + id, a.token)
      } catch (err) {
        if (!err.transport && !err.status) return stop('local request failure')
        if (err.status < 500 && err.status !== 408) {
          return stop('non-retryable ' + (post ? 'POST' : 'GET') + ' status ' + err.status)
        }
        const code = err.status ?? 'transport'
        for (const counts of [metrics.failures, post ? metrics.postFailures : metrics.getFailures]) {
          counts[code] = (counts[code] ?? 0) + 1
        }
        if (err.transport) unavailable.set(key, performance.now() + 10000)
        failures++
        metrics.retries++
        if (post) {
          pending = 'unknown'
        } else {
          if (failures >= 8) return stop('confirmation retries exhausted')
          repeatRead = true
          await backoff(failures)
        }
        continue
      }
      if (!response.host) return stop('missing receipt upstream')
      peers.add(response.host)
      if (post) {
        pending = response.status
        if (pending === 409) metrics.conflicts++
        continue
      }
      const rows = response.body
      if (!Array.isArray(rows)) return stop('invalid receipt response')
      if (!rows.length && pending === 'unknown') {
        if (failures >= 8) return stop('submission retries exhausted')
        await backoff(failures)
        pending = undefined
        repeatRead = false
        continue
      }
      if (rows.length !== 1 || rows[0]?.id !== id || rows[0].amount !== id * 3 || rows[0].owner_id !== a.id) {
        return stop(pending === 409 ? 'receipt business conflict' : 'receipt mismatch')
      }
      if (pending === 409) metrics.confirmedConflicts++
      if (pending === 'unknown' && attempts === 1) metrics.recoveredWithoutRepost++
      return true
    }
  }
  async function worker() {
    while (!failed && next < count) {
      const id = start + next++
      const begin = performance.now()
      if (!await confirm(id) || failed) return
      const line = id + ' ' + Date.now() + '\n'
      try {
        if (files.writeSync(journal, line) !== line.length) return stop('receipt journal short write')
        confirmed.push(id)
        latencies.push(performance.now() - begin)
        if (confirmed.length === 16) files.writeFileSync('/tmp/' + name + '.started', '1')
      } catch { return stop('receipt journal write failed') }
      if (paceMs) await sleep(Math.max(0, paceMs - (performance.now() - begin)))
    }
  }
  try { journal = files.openSync('/tmp/' + name + '.ack', 'wx', 0o600) }
  catch { return { failed: 'receipt journal open failed' } }
  await Promise.all(Array.from({ length: concurrency }, worker))
  try { files.fsyncSync(journal) } catch { stop('receipt journal sync failed') }
  try { files.closeSync(journal) } catch { stop('receipt journal close failed') }
  metrics.retryWaitMs = Math.round(metrics.retryWaitMs)
  if (failed) return { failed, ...metrics }
  const elapsed = performance.now() - started
  latencies.sort((x, y) => x - y)
  const percentile = n => Math.ceil(latencies[Math.ceil(n * latencies.length) - 1])
  check(confirmed.length === count && new Set(confirmed).size === count, 'unconfirmed receipts')
  return { name, start, count, concurrency, paceMs, confirmed: confirmed.length, distinctUpstreams: peers.size,
    ...metrics, errors: count - confirmed.length, elapsedMs: Math.round(elapsed),
    confirmedPerSecond: +(confirmed.length * 1000 / elapsed).toFixed(1),
    p50Ms: percentile(.5), p95Ms: percentile(.95), p99Ms: percentile(.99) }
}

async function main() {
  if (stage === 'ready') {
    for (let i = 0; i < 90; i++) {
      try {
        await request('readiness ' + args[0].split('/')[0], args[0], null, {}, args[0].endsWith('/api/health') ? [200, 204] : [200])
        return { ready: true }
      } catch { await wait(250) }
    }
    throw Error()
  }
  if (stage === 'identity' || stage === 'users') {
    const a = await signup('a')
    const b = await signup('b')
    check(a.id !== b.id, 'duplicate identity')
    for (const [subject, issuer] of [[a, 'b'], [b, 'a']]) {
      const who = await request('cross Auth', 'auth-' + issuer + ':9999/user', subject.token)
      check(who.body.id === subject.id, 'wrong user')
    }
    fs.writeFileSync(path, JSON.stringify({ a, b }), { flag: 'wx', mode: 0o600 })
    if (stage === 'users') return { users: 2 }
    await request('initial receipt', gate('a') + 'rest/receipts', a.token, json({ id: 1, amount: 3 }), [201])
    for (const letter of 'ab') await verifyIdentity(a, b, gate(letter))
    return { users: 2, crossReplica: true, rls: true, rejectedInvalidToken: true }
  }
  const { a, b } = JSON.parse(fs.readFileSync(path, 'utf8'))
  if (stage === 'route-set') {
    let matched = 0
    for (let round = 0; round < 35; round++) {
      const matches = await Promise.all(['a', 'b'].map(async letter => {
        const hosts = new Set()
        for (let i = 0; i < 16; i++) {
          const response = await request('drain probe', gate(letter) + 'rest/receipts?id=eq.1', a.token)
          check(response.body[0]?.owner_id === a.id, 'drain RLS')
          hosts.add(response.host)
        }
        return hosts.size === args.length && args.every(item => hosts.has(item))
      }))
      matched = matches.every(Boolean) ? matched + 1 : 0
      if (matched >= 2) return { eligible: args.length }
      await wait(70)
    }
    check(false, 'ingress did not converge to expected replica set')
  }
  if (stage === 'store') return { phase: args[0], passed: await store(a, b, args[0]) }
  if (stage === 'verify') return { acceptedOriginalToken: await verifyIdentity(a, b, gate(args[0])) }
  if (stage === 'load') return load(a, args[0], Number(args[1]), Number(args[2]), args[3], Number(args[4]), Number(args[5]))
  if (stage === 'edge') {
    const seen = new Set()
    for (let i = 0; i < 16; i++) {
      const result = await request('Edge gateway', gate(args[0]) + 'edge/invoke', a.token)
      check(result.body.release === args[1], 'wrong release served')
      seen.add(result.body.member)
    }
    return { serving: [...seen].sort() }
  }
  throw Error()
}

function finish(result) {
  if (stage !== 'load') return console.log(JSON.stringify(result))
  const file = '/tmp/' + args[0] + '.json'
  fs.writeFileSync(file + '.tmp', JSON.stringify(result), { flag: 'wx' })
  fs.renameSync(file + '.tmp', file)
}
if (require.main === module) main().then(finish).catch(() => finish({ failed: step }))
else module.exports = { load }
