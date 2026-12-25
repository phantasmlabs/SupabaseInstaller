// Disposable shop fixture only. Keep passwords and tokens in this process.
const assert = require('node:assert/strict')
const { randomBytes } = require('node:crypto')
const WebSocket = require('ws')
const hosts = JSON.parse(process.argv[1])
const { SERVICE_KEY, ANON_KEY } = process.env
let step = 'login'

async function api(url, token, body) {
  const res = await fetch('http://' + url, {
    method: body ? 'POST' : 'GET', signal: AbortSignal.timeout(8000),
    headers: { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' },
    body: body ? JSON.stringify(body) : undefined,
  })
  if (!res.ok) { step += ' ' + res.status; throw Error() }
  return res
}

async function run() {
  const auth = hosts.auth + ':9999'
  const login = { email: 'continuity-' + randomBytes(8).toString('hex') + '@example.test', password: randomBytes(24).toString('hex') }
  const user = await (await api(auth + '/admin/users', SERVICE_KEY, { ...login, email_confirm: true })).json()
  const session = await (await api(auth + '/token?grant_type=password', ANON_KEY, login)).json()
  assert(user.id && session.user.id === user.id && session.access_token)
  step = 'owner-scoped REST write and read'
  const table = hosts.rest + ':3000/continuity_orders'
  await api(table, session.access_token, { id: 11, owner: user.id })
  assert.deepEqual(await (await api(table, session.access_token)).json(), [{ id: 11, owner: user.id }])
  assert.deepEqual(await (await api(table, ANON_KEY)).json(), [])
  step = 'invoice'
  assert.equal(await (await api(hosts.functions + ':9000/invoice', ANON_KEY)).text(), 'invoice-v1')
  step = 'Realtime heartbeat'
  await new Promise((resolve, reject) => {
    const ws = new WebSocket('ws://' + hosts.realtime + ':4000/socket/websocket?vsn=1.0.0&apikey=' + ANON_KEY,
      { headers: { Host: 'realtime-dev.localhost' }, handshakeTimeout: 5000 })
    const timer = setTimeout(() => { ws.terminate(); reject(Error()) }, 8000)
    ws.on('error', reject)
    ws.on('close', () => { clearTimeout(timer); reject(Error()) })
    ws.once('open', () => ws.send(JSON.stringify({ topic: 'phoenix', event: 'heartbeat', payload: {}, ref: '1' })))
    ws.on('message', data => {
      const msg = JSON.parse(data)
      if (msg.event === 'phx_reply' && msg.ref === '1' && msg.payload.status === 'ok') {
        clearTimeout(timer)
        resolve()
        ws.terminate()
      }
    })
  })
}
run().then(() => console.log('verified')).catch(() => { console.log(step) })
