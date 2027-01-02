import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Database } from 'lucide-react'
import { useRef, useState, type FormEvent } from 'react'
import { useNavigate } from 'react-router-dom'
import { Alert } from '@/components/ui/alert'
import { Button } from '@/components/ui/button'
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from '@/components/ui/card'
import { Field, FieldDescription, FieldLabel } from '@/components/ui/field'
import { Input } from '@/components/ui/input'
import { apiFetch, setCSRFToken } from '../../api/client'
import { setupStatus } from '../../api/session'
import { LoginChallenge } from './LoginChallenge'

interface LoginForm { username: string; password: string; code?: string; turnstileToken?: string }
export function LoginPage() {
  const client = useQueryClient()
  const navigate = useNavigate()
  const pending = useRef(false)
  const [token, setToken] = useState('')
  const [attempt, setAttempt] = useState(0)
  const setup = useQuery({ ...setupStatus, staleTime: 30_000 })
  const siteKey = setup.data?.turnstileSiteKey
  const ready = !!setup.data && (!siteKey || !!token)
  const login = useMutation({
    mutationFn: (values: LoginForm) => apiFetch<{ csrfToken: string }>('/api/session', {
      method: 'POST', body: JSON.stringify(values),
    }),
    onSuccess: session => {
      client.clear()
      setCSRFToken(session.csrfToken)
      navigate('/projects', { replace: true })
    },
  })
  async function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (!ready || pending.current) return
    const data = new FormData(event.currentTarget)
    pending.current = true
    try {
      await login.mutateAsync({
        turnstileToken: siteKey ? token : undefined,
        username: String(data.get('username') ?? ''),
        password: String(data.get('password') ?? ''),
        code: String(data.get('code') ?? ''),
      })
    } catch {
      if (siteKey) {
        setToken('')
        setAttempt(n => n + 1)
      }
    } finally {
      pending.current = false
    }
  }
  return <main className="auth-layout"><Card className="w-full max-w-md"><CardHeader><div className="mb-4 flex items-center gap-2 font-semibold"><span className="inline-flex size-9 items-center justify-center rounded-lg border border-primary/25 bg-primary/10 text-primary"><Database className="size-5" /></span>Supabase Manager</div><p className="eyebrow">Server administration</p><CardTitle>Welcome back</CardTitle><CardDescription>Sign in to manage your self-hosted servers.</CardDescription></CardHeader><CardContent><form onSubmit={submit} method="post" className="space-y-4"><Field><FieldLabel htmlFor="login-username">Username</FieldLabel><Input id="login-username" autoComplete="username" required aria-describedby="login-username-description" name="username" /><FieldDescription id="login-username-description">Your Manager username.</FieldDescription></Field><Field><FieldLabel htmlFor="login-password">Password</FieldLabel><Input id="login-password" type="password" autoComplete="current-password" required aria-describedby="login-password-description" name="password" /><FieldDescription id="login-password-description">Your credentials are used only for this session.</FieldDescription></Field><Field><FieldLabel htmlFor="login-code">Authenticator or recovery code</FieldLabel><Input id="login-code" type="password" autoComplete="one-time-code" maxLength={32} name="code" /><FieldDescription>Leave blank until you set up MFA.</FieldDescription></Field>
    {setup.isError && <Button type="button" variant="outline" onClick={() => setup.refetch()}>Retry loading login settings</Button>}
    {siteKey && <LoginChallenge key={siteKey + attempt} siteKey={siteKey} onToken={setToken} />}
    {login.error && <Alert variant="destructive">{login.error.message}</Alert>}<Button type="submit" className="w-full" disabled={!ready || login.isPending}>{login.isPending ? 'Signing in…' : 'Sign in'}</Button></form></CardContent></Card></main>
}
