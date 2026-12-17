// Browser module. Pass createClient from @supabase/supabase-js and your public key.
export function createSocialLogin(createClient, publicKey) {
  const client = createClient('https://api.example.com', publicKey, {
    auth: { flowType: 'pkce', detectSessionInUrl: false },
  })
  const provider = 'custom:wechat'
  const linkCallback = new URL('/auth/link/callback', window.location.origin)
  const pending = 'social-link:' + new URL(client.supabaseUrl || window.location.origin).origin
  const callback = new URL('/auth/callback', window.location.origin)
  let exchange

  async function start() {
    const { error } = await client.auth.signInWithOAuth({
      provider,
      options: { redirectTo: callback.href },
    })
    if (error) throw error
  }

  function failure(code) {
    return Object.assign(new Error(code), { code })
  }

  async function currentUser() {
    const { data, error } = await client.auth.getUser()
    if (error) throw error
    if (!data.user || data.user.is_anonymous) throw failure('verified_session_required')
    return data.user
  }

  async function link() {
    const user = await currentUser()
    if (user.identities?.some(i => i.provider === provider)) throw failure('already_linked')
    const key = JSON.stringify({ owner: user.id, provider, at: Date.now() })
    window.sessionStorage.setItem(pending, key)
    try {
      const { error } = await client.auth.linkIdentity({
        provider, options: { redirectTo: linkCallback.href },
      })
      if (error) throw error
    } catch (error) {
      window.sessionStorage.removeItem(pending)
      throw error
    }
  }

  async function unlink(identityId) {
    const user = await currentUser()
    const identities = user.identities ?? []
    const target = identities.find(i => i.provider === provider && i.identity_id === identityId)
    if (!identityId || !target) throw failure('identity_not_found')
    if (!identities.some(i => i.identity_id && i.identity_id !== identityId && i.provider !== provider))
      throw failure('last_identity')
    const { error } = await client.auth.unlinkIdentity(target)
    if (error) throw error
    return currentUser()
  }

  async function finish() {
    const url = new URL(window.location.href)
    const linking = url.pathname === linkCallback.pathname
    if (!linking && url.pathname !== callback.pathname) throw new Error('Unexpected callback path')
    const codes = url.searchParams.getAll('code')
    const denied = url.searchParams.has('error') || url.searchParams.has('error_code')
      || new URLSearchParams(url.hash.slice(1)).has('error')
    window.history.replaceState(null, '', url.pathname)
    let owner
    if (linking) {
      const saved = window.sessionStorage.getItem(pending)
      window.sessionStorage.removeItem(pending)
      const attempt = JSON.parse(saved || 'null')
      if (!attempt || attempt.provider !== provider || Date.now() - attempt.at > 600000)
        throw failure('link_expired')
      owner = attempt.owner
      if ((await currentUser()).id !== owner) throw failure('account_changed')
      if (url.searchParams.get('error_code') === 'identity_already_exists')
        throw failure('identity_already_exists')
    }
    if (denied) throw new Error('Sign-in was cancelled or denied')
    if (codes.length !== 1 || !codes[0].trim()) throw new Error('Invalid sign-in callback')
    const { data, error } = await client.auth.exchangeCodeForSession(codes[0])
    if (error) throw error
    if (!data?.session) throw new Error('Missing session')
    if (linking && data.session.user.id !== owner) {
      await client.auth.signOut({ scope: 'local' })
      throw failure('account_changed')
    }
    if (linking && !(await currentUser()).identities?.some(i => i.provider === provider))
      throw failure('link_unconfirmed')
    return data.session
  }

  // Share one instance across route renders so the code is exchanged only once.
  return { client, start, link, unlink, complete: () => (exchange ??= finish()) }
}
