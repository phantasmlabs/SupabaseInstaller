import { useState } from 'react'
import { BookOpen } from 'lucide-react'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { apiFetch } from '../../api/client'
import type { CaptchaConfig, UpdateSecretInput } from '../../api/types'
import { SecretEditor, Toggle } from '../project/configuration/fields'
import { useAuthenticationWorkspace, type AuthenticationWorkspaceContext } from './AuthenticationWorkspace'

const empty: CaptchaConfig = { enabled: false, provider: 'turnstile', siteKey: '', secretSet: false, secret: { action: '' } }
const providers = {
  turnstile: { name: 'Cloudflare Turnstile', script: 'https://challenges.cloudflare.com/turnstile/v0/api.js', widget: 'cf-turnstile' },
  hcaptcha: { name: 'hCaptcha', script: 'https://js.hcaptcha.com/1/api.js', widget: 'h-captcha' },
}

export function CaptchaPage() {
  const context = useAuthenticationWorkspace()
  return <CaptchaSettings key={context.projectId + ':' + context.revision} {...context} />
}

function CaptchaSettings({ projectId, auth, revision, services, requestSave }: AuthenticationWorkspaceContext) {
  const saved = auth.captcha ?? empty
  const [enabled, setEnabled] = useState(saved.enabled)
  const [provider, setProvider] = useState(saved.provider)
  const [siteKey, setSiteKey] = useState(saved.siteKey)
  const [secret, setSecret] = useState<UpdateSecretInput>({ action: '' })
  const [error, setError] = useState('')
  const [generation, reset] = useState(0)
  const k3s = projectId.startsWith('ha.k3s-')
  const configured = saved.secretSet && provider === saved.provider
  const dirty = { enabled: enabled !== saved.enabled, provider: provider !== saved.provider, siteKey: siteKey !== saved.siteKey, secret: secret.action === 'replace' || secret.action === 'remove' }
  const changed = Object.values(dirty).some(Boolean)
  const selected = providers[provider]
  const validSite = /^[a-zA-Z0-9_-]{1,256}$/.test(siteKey)
  function submit() {
    if ((enabled || siteKey) && !validSite) return setError('Enter a valid public site key.')
    if (secret.action === 'replace' && (!secret.value.trim() || secret.value === siteKey)) return setError('Enter the private secret, distinct from the public site key.')
    if (enabled && secret.action !== 'replace' && (!configured || secret.action === 'remove')) return setError('Enter the secret key for this provider before enabling CAPTCHA.')
    if (saved.secretSet && !configured && secret.action !== 'replace') return setError('Changing providers requires a new secret key.')
    if (k3s && !enabled && secret.action === 'replace') return setError('K3s stores a secret only while CAPTCHA is enabled.')
    const value: CaptchaConfig = { enabled, provider, siteKey, secretSet: configured, secret: configured && !secret.action ? { action: 'retain' } : secret }
    setError('')
    requestSave({ section: 'captcha', value, dirty, setError: (_, message) => setError(message), onQueued: () => { setSecret({ action: '' }); reset(n => n + 1) } })
  }
  return <main className="page auth-page auth-reference-page dashboard-stack">
    <header className="page-heading auth-reference-heading"><div><h1>CAPTCHA</h1><p className="muted">Protect password sign-in, sign-up, password recovery and email or SMS code requests.</p></div>
      <a className="auth-docs-link" href="https://supabase.com/docs/guides/auth/auth-captcha" target="_blank" rel="noreferrer"><BookOpen aria-hidden="true" />Docs</a>
    </header>
    <form className="auth-settings-card" onSubmit={e => { e.preventDefault(); submit() }}>
      <div className="space-y-5 p-6">
        <Toggle id="captcha-enabled" label="Enable CAPTCHA" checked={enabled} disabled={!services.auth} onChange={setEnabled} description="Update your clients first. Requests without a valid token will fail. OAuth redirects are unaffected." />
        {!services.auth && <p role="alert">Enable the Auth service before turning on CAPTCHA.</p>}
        {k3s && <p className="muted">Disabling CAPTCHA on K3s removes its stored secret.</p>}
        <div className="grid gap-5 sm:grid-cols-2">
          <label className="grid gap-2 text-sm font-medium">Provider
            <select className="h-9 rounded-md border bg-background px-3" value={provider} onChange={e => { setProvider(e.target.value as CaptchaConfig['provider']); setSiteKey(''); setSecret({ action: '' }); setError('') }}>
              <option value="turnstile">Cloudflare Turnstile</option><option value="hcaptcha">hCaptcha</option>
            </select>
          </label>
          <label className="grid gap-2 text-sm font-medium">Site key<Input value={siteKey} autoComplete="off" placeholder="Public widget key" onChange={e => setSiteKey(e.target.value.trim())} /></label>
        </div>
        <SecretEditor key={provider + generation} label="Secret key" configured={configured} secret={secret} onChange={setSecret} />
        {secret.action === 'remove' && <p role="status">The saved secret will be removed on apply.</p>}
        {error && <p role="alert" className="text-sm text-destructive">{error}</p>}
      </div>
      <div className="auth-reference-card-footer"><Button type="submit" disabled={!changed}>Save changes</Button></div>
    </form>
    <section className="auth-settings-card space-y-3 p-6">
      <h2 className="font-medium">Integration guide</h2>
      <p className="text-sm text-muted-foreground">Allow your application hostname in {selected.name}. Render this widget inside the sign-in form. Read its response on submit and reset the widget after every attempt. Keep the secret key on the server.</p>
      <pre className="overflow-auto rounded-md bg-muted p-4 text-xs leading-6">{`<script src="${selected.script}" async defer></script>
<div class="${selected.widget}" data-sitekey="${validSite ? siteKey : 'YOUR_SITE_KEY'}"></div>`}</pre>
      <pre className="overflow-auto rounded-md bg-muted p-4 text-xs leading-6">{`const captchaToken = new FormData(form).get('${selected.widget}-response')
if (typeof captchaToken === 'string' && captchaToken) {
  try {
    const { error } = await supabase.auth.signInWithPassword({
      email, password, options: { captchaToken }
    })
    if (error) throw error
  } finally {
    ${provider}.reset()
  }
}`}</pre>
      <p className="text-sm text-muted-foreground">For REST requests, send the token in <code>gotrue_meta_security.captcha_token</code>. Use a fresh token for each request.</p>
    </section>
    {!k3s && !changed && saved.secretSet && saved.siteKey && <CaptchaTest id={projectId} revision={revision} />}
  </main>
}

function CaptchaTest({ id, revision }: { id: string; revision: number }) {
  const [token, setToken] = useState('')
  const [busy, setBusy] = useState(false)
  const [result, setResult] = useState('')
  async function test() {
    setBusy(true)
    setResult('')
    try {
      const { success } = await apiFetch<{ success: boolean }>(`/api/projects/${encodeURIComponent(id)}/configuration/captcha/test`, { method: 'POST', body: JSON.stringify({ revision, token: token.trim() }) })
      setResult(success ? 'Provider accepted the token.' : 'Token rejected. Check the keys and try a fresh token.')
    } catch (e) { setResult(e instanceof Error ? e.message : 'Verification failed.') }
    finally { setToken(''); setBusy(false) }
  }
  return <section className="auth-settings-card space-y-3 p-6">
    <h2 className="font-medium">Test saved keys</h2>
    <p className="text-sm text-muted-foreground">Paste an unused response from your widget. This sends it to the provider for verification and consumes the token without signing in.</p>
    <div className="flex flex-wrap gap-3"><Input className="min-w-48 flex-1" type="password" autoComplete="off" aria-label="Response token" placeholder="Response token" disabled={busy} value={token} onChange={e => setToken(e.target.value)} /><Button type="button" variant="outline" disabled={busy || !token.trim()} onClick={test}>Test CAPTCHA</Button></div>
    <p role="status" className="text-sm">{result}</p>
  </section>
}
