import test from 'node:test'
import assert from 'node:assert/strict'
import { createSocialLogin } from '../apps/web/src/features/authentication/social-login.mjs'

function fixture(t, suffix, result = { data: { session: { user: { id: 'one' } } } }) {
  const calls = []
  const origin = 'https://app.example.test'
  globalThis.window = {
    location: new URL(origin + suffix),
    history: { replaceState(_, __, path) { window.location = new URL(path, origin) } },
  }
  t.after(() => { delete globalThis.window })
  const login = createSocialLogin((url, key, { auth }) => {
    assert.equal(key, 'public')
    assert.deepEqual(auth, { flowType: 'pkce', detectSessionInUrl: false })
    return { auth: {
      signInWithOAuth(options) { calls.push(options); return {} },
      exchangeCodeForSession(code) { calls.push(code); return result },
    } }
  }, 'public')
  return { login, calls }
}

test('starts PKCE and exchanges once across concurrent callback renders', async t => {
  const { login, calls } = fixture(t, '/auth/callback?code=abc%2Bdef')
  await login.start()
  const sessions = await Promise.all([login.complete(), login.complete()])
  assert.equal(sessions[0].user.id, 'one')
  assert.equal(sessions[0], sessions[1])
  assert.equal(window.location.search, '')
  assert.deepEqual(calls, [{ provider: 'custom:wechat', options: { redirectTo: 'https://app.example.test/auth/callback' } }, 'abc+def'])
})

for (const path of ['/other?code=x', '/auth/callback', '/auth/callback?code=a&code=b',
  '/auth/callback?error=cancelled&code=x', '/auth/callback?code=x#error=access_denied']) {
  test('rejects ' + path, async t => {
    const { login, calls } = fixture(t, path)
    await assert.rejects(login.complete())
    assert.deepEqual(calls, [])
    if (path.startsWith('/auth/')) assert.equal(window.location.href, 'https://app.example.test/auth/callback')
  })
}

test('returns SDK errors without attempting a second exchange', async t => {
  const { login, calls } = fixture(t, '/auth/callback?code=used', { error: new Error('expired') })
  await assert.rejects(login.complete(), /expired/)
  await assert.rejects(login.complete(), /expired/)
  assert.deepEqual(calls, ['used'])
})

function identityFixture(t, identities) {
  const { login, calls } = fixture(t, '/auth/link/callback?code=link')
  const storage = new Map()
  window.sessionStorage = {
    setItem(key,value) { storage.set(key,value) },
    getItem(key) { return storage.get(key) },
    removeItem(key) { storage.delete(key) },
  }
  const user = { id:'one', identities }
  Object.assign(login.client.auth, {
    getUser() { return { data:{ user } } },
    linkIdentity(options) { calls.push(options); return {} },
    unlinkIdentity(identity) { calls.push(identity); user.identities = user.identities.filter(i => i !== identity); return {} },
  })
  return { login, calls, user }
}
const email = { provider:'email', identity_id:'e' }
const wechat = { provider:'custom:wechat', identity_id:'w' }

test('links once to the original account then removes only the selected identity', async t => {
  const { login, calls, user } = identityFixture(t,[email])
  await login.link()
  assert.equal(calls[0].options.redirectTo,'https://app.example.test/auth/link/callback')
  user.identities.push(wechat)
  await Promise.all([login.complete(),login.complete()])
  assert.equal(calls.length,2)
  await assert.rejects(login.link(),{code:'already_linked'})
  await assert.rejects(login.unlink('e'),{code:'identity_not_found'})
  assert.deepEqual((await login.unlink('w')).identities,[email])
  assert.equal(calls[2],wechat)
})

test('refuses to remove the only identity', async t => {
  const { login, calls } = identityFixture(t,[wechat])
  await assert.rejects(login.unlink('w'), {code:'last_identity'})
  assert.deepEqual(calls,[])
})

test('never exchanges a link code after the active account changes', async t => {
  const {login, calls, user} = identityFixture(t,[email])
  await login.link()
  user.id = 'other'
  await assert.rejects(login.complete(), {code:'account_changed'})
  assert.equal(calls.length,1)
})

test('keeps accounts separate when GoTrue rejects a conflicting link', async t => {
  const {login,calls} = identityFixture(t,[email])
  await login.link()
  window.location.search = '?error=conflict&error_code=identity_already_exists'
  await assert.rejects(login.complete(), {code:'identity_already_exists'})
  assert.equal(calls.length,1)
  assert.equal(window.location.search,'')
})
