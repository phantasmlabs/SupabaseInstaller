// Offline tests of the same workload code shipped into the disposable client.
const assert = require('node:assert/strict')
const { test } = require('node:test')
const { load } = require('./client.cjs')

const receipt = { id: 2, amount: 6, owner_id: 'owner' }
const match = { status: 200, body: [receipt] }
const empty = { status: 200, body: [] }

async function run(t, steps, methods, overrides = {}) {
  const calls = [], lines = [], waits = []
  let closed = false
  // Never fall through to a network request, including unexpected retries.
  t.mock.method(globalThis, 'fetch', async (url, options) => {
    const step = steps[calls.length]
    calls.push({ url, options })
    if (!step || step === 'transport') throw Error('not for reports')
    return {
      status: step.status ?? step,
      headers: { get: () => step.noHost ? null : 'rest-a:3000' },
      async text() {
        if (step.brokenBody) throw Error('interrupted response')
        return JSON.stringify(step.body ?? {})
      },
    }
  })
  const journal = {
    openSync: () => 1,
    writeSync(fd, line) { lines.push(line); return line.length },
    fsyncSync() {},
    closeSync() { closed = true },
    ...overrides,
  }
  const result = await load({ id: 'owner', token: 'synthetic' }, 'offline', 2, 1, 'ab', 1, 0,
    journal, async ms => { waits.push(ms) })
  assert.equal(calls.map(c => c.options.method === 'POST' ? 'P' : 'G').join(''), methods)
  assert.equal(calls.length, steps.length)
  for (const { url, options } of calls) {
    assert.equal(options.headers.Authorization, 'Bearer synthetic')
    if (options.method === 'POST') {
      assert.match(url, /^http:\/\/gate-[ab]:8080\/rest\/receipts$/)
      assert.deepEqual(JSON.parse(options.body), { id: 2, amount: 6 })
    } else {
      assert.match(url, /^http:\/\/gate-[ab]:8080\/rest\/receipts\?id=eq\.2$/)
    }
  }
  assert.equal(closed, true)
  if (!result.failed) {
    assert.equal(result.confirmed, 1)
    assert.equal(result.errors, 0)
    assert.equal(lines.length, 1)
    assert.match(lines[0], /^2 \d+\n$/)
    assert.equal(result.postAttempts, 1 + result.postRetries)
    assert.equal(result.getAttempts, result.postAttempts + result.getRetries)
    assert.equal(result.retries, Object.values(result.failures).reduce((a, b) => a + b, 0))
  }
  assert.doesNotMatch(JSON.stringify(result), /not for reports|synthetic/)
  return { result, lines, waits }
}

test('201 followed by failed GETs retries only GET', async t => {
  const { result, waits } = await run(t, [201, 503, 'transport', match], 'PGGG')
  assert.equal(result.failed, undefined)
  assert.deepEqual(result.postFailures, {})
  assert.deepEqual(result.getFailures, { 503: 1, transport: 1 })
  assert.equal(result.getRetries, 2)
  assert.equal(result.postRetries, 0)
  assert.deepEqual(waits, [100, 200])
})

test('a known status survives a broken POST body and cannot authorize another POST', async t => {
  const { result } = await run(t, [{ status: 201, brokenBody: true }, empty], 'PG')
  assert.equal(result.failed, 'receipt mismatch')
  assert.equal(result.retries, 0)
})

test('a lost acknowledgement is recovered under the same identity without a second POST', async t => {
  const { result } = await run(t, ['transport', 502, match], 'PGG')
  assert.equal(result.failed, undefined)
  assert.equal(result.recoveredWithoutRepost, 1)
  assert.deepEqual(result.postFailures, { transport: 1 })
  assert.deepEqual(result.getFailures, { 502: 1 })
  assert.deepEqual(result.failures, { 502: 1, transport: 1 })
  assert.equal(result.postRetries, 0)
})

test('only an authoritative empty read allows a repeat POST', async t => {
  const { result } = await run(t, [503, 503, empty, 201, match], 'PGGPG')
  assert.equal(result.failed, undefined)
  assert.equal(result.postRetries, 1)
  assert.equal(result.getRetries, 1)
  assert.equal(result.recoveredWithoutRepost, 0)
  assert.deepEqual(result.failures, { 503: 2 })
})

test('late commit after an empty read requires exact confirmation of the 409', async t => {
  const { result } = await run(t, ['transport', empty, 409, 503, match], 'PGPGG')
  assert.equal(result.failed, undefined)
  assert.equal(result.conflicts, 1)
  assert.equal(result.confirmedConflicts, 1)
  assert.equal(result.postRetries, 1)
})

test('concurrent workers keep independent keys and journal each confirmation once', async t => {
  const issued = [], reads = new Set(), log = [], markers = []
  t.mock.method(globalThis, 'fetch', async (url, options) => {
    const post = options.method === 'POST'
    const id = post ? JSON.parse(options.body).id : Number(url.split('eq.')[1])
    if (post) {
      issued.push(id)
      if (id % 2) throw Error('reply lost after commit')
    }
    const fail = !post && id % 4 === 0 && !reads.has(id)
    if (!post) reads.add(id)
    return {
      status: post ? 201 : fail ? 503 : 200,
      headers: { get: () => 'rest-a:3000' },
      text: async () => JSON.stringify([{ id, amount: id * 3, owner_id: 'owner' }]),
    }
  })
  const files = {
    openSync: () => 1,
    writeSync(fd, line) { log.push(Number(line.split(' ')[0])); return line.length },
    writeFileSync() { markers.push(log.length) },
    fsyncSync() {},
    closeSync() {},
  }
  const result = await load({ id: 'owner', token: 'synthetic' }, 'offline', 1, 32, 'ab', 8, 0, files, async () => {})
  const expected = Array.from({ length: 32 }, (_, i) => i + 1)
  assert.equal(result.failed, undefined)
  assert.deepEqual(issued.sort((a, b) => a - b), expected)
  assert.deepEqual(log.sort((a, b) => a - b), expected)
  assert.deepEqual(markers, [16])
  assert.equal(result.postAttempts, 32)
  assert.equal(result.getAttempts, 40)
  assert.equal(result.recoveredWithoutRepost, 16)
  assert.deepEqual(result.failures, { 503: 8, transport: 16 })
})

for (const [name, body] of [
  ['missing', []], ['duplicate', [receipt, receipt]], ['wrong id', [{ ...receipt, id: 3 }]],
  ['wrong amount', [{ ...receipt, amount: 0 }]], ['wrong owner', [{ ...receipt, owner_id: 'other' }]],
]) {
  test('a 409 with ' + name + ' receipt fails without resubmission', async t => {
    const { result, lines } = await run(t, [409, { status: 200, body }], 'PG')
    assert.equal(result.failed, 'receipt business conflict')
    assert.equal(result.confirmedConflicts, 0)
    assert.equal(lines.length, 0)
  })
}

for (const [why, steps, methods] of [
  ['non-retryable POST status 403', [403], 'P'],
  ['non-retryable GET status 401', [201, 401], 'PG'],
  ['invalid receipt response', [504, { status: 200, body: {} }], 'PG'],
  ['missing receipt upstream', ['transport', { ...empty, noHost: true }], 'PG'],
  ['confirmation retries exhausted', [201, ...Array(8).fill(503)], 'P' + 'G'.repeat(8)],
  ['submission retries exhausted', Array(8).fill([503, empty]).flat(), 'PG'.repeat(8)],
]) {
  test(why, async t => {
    const { result, lines } = await run(t, steps, methods)
    assert.equal(result.failed, why)
    assert.equal(lines.length, 0)
  })
}

for (const [why, overrides] of [
  ['write failed', { writeSync() { throw Error('not for reports') } }],
  ['short write', { writeSync: () => 1 }],
  ['sync failed', { fsyncSync() { throw Error('not for reports') } }],
]) {
  test('journal ' + why + ' is local and never triggers another POST', async t => {
    const { result } = await run(t, [201, match], 'PG', overrides)
    assert.equal(result.failed, 'receipt journal ' + why)
    assert.equal(result.retries, 0)
    assert.deepEqual(result.failures, {})
  })
}
