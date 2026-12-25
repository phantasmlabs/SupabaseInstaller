import { useState, type FormEvent } from 'react'
import { useQuery } from '@tanstack/react-query'
import { apiFetch } from '../../api/client'
import type { SessionResponse } from '../../api/session'
import { Button } from '../../components/ui/button'
import { Input } from '../../components/ui/input'
import { Alert } from '../../components/ui/alert'
import { ClusterHealth, type HealthSample } from '../ha/ClusterHealth'

type Member = { username: string; role: string; mfa: boolean }
type Account = Pick<SessionResponse, 'role' | 'mfa' | 'username'>
export function AccessPanel({ account }: { account: Account }) {
  const [seed, setSeed] = useState('')
  const [rescue, setRescue] = useState('')
  const [target, setTarget] = useState<Member>()
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const [notice, setNotice] = useState('')
  const manage = account.role === 'admin' && !!account.mfa
  const members = useQuery({ queryKey: ['access',account.username], enabled: manage, gcTime: 0, retry: false,
    queryFn: () => apiFetch<Member[]>('/api/access') })
  const action = manage ? target ? 'role' : 'create' : seed ? 'confirm' : 'enroll'
  const replace = account.role === 'viewer' || account.role === 'auditor'
  async function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (busy) return
    const form = event.currentTarget
    const fields = Object.fromEntries(new FormData(form))
    setBusy(true)
    setError('')
    setNotice('')
    try {
      const result = await apiFetch<{value:string}>('/api/access', {method:'POST',body:JSON.stringify({...fields,action})})
      form.reset()
      if (action === 'enroll') setSeed(result.value)
      else if (action === 'confirm') { setSeed(''); setRescue(result.value) }
      else { setTarget(undefined); setNotice('Access updated.'); await members.refetch() }
    } catch (reason) {
      setError(reason instanceof Error ? reason.message : 'Access update failed.')
    } finally { setBusy(false) }
  }
  if (rescue) return <section className="my-5 space-y-3 rounded-xl border p-5">
    <h2>Save your one-time recovery code</h2>
    <p>Keep this code offline. All sessions have been signed out. Use a new authenticator code at your next sign-in.</p>
    <code className="block break-all select-all rounded bg-muted p-3">{rescue}</code>
    <a className="underline" href="/login">I saved the code. Sign in again</a>
  </section>
  return <section className="my-5 space-y-4 rounded-xl border p-5">
    <h2 className="font-semibold">{manage ? 'Team access · MFA enabled' : 'Set up an authenticator'}</h2>
    {manage && <>
      <p className="text-sm text-muted-foreground">Viewers see health. Auditors can also read and export audit history. Members must replace their initial password and enroll in MFA.</p>
      {members.isError && <Alert variant="destructive">Unable to load accounts.</Alert>}
      {members.data?.map(m=><div key={m.username} className="flex flex-wrap items-center justify-between gap-2 border-b py-2 text-sm">
        <strong>{m.username}</strong><span>{m.role} · {m.mfa?'MFA enabled':'Enrollment pending'}</span>
        {['viewer','auditor'].includes(m.role)&&<Button variant="outline" size="sm" onClick={()=>setTarget(m)}>Edit {m.username}</Button>}
      </div>)}
      <h3>{target ? 'Change access for '+target.username : 'Add a member'}</h3>
    </>}
    {seed && <div className="space-y-2 text-sm"><p>Add this setup key to your authenticator for {account.username}. Choose time-based codes. The key expires in 10 minutes.</p>
      <code className="block break-all select-all rounded bg-muted p-3">{seed}</code></div>}
    <form key={action+target?.username} className="grid max-w-md gap-3 text-sm" onSubmit={submit}>
      {manage && <>
        <label>Username<Input name="username" required defaultValue={target?.username} readOnly={!!target} autoComplete="off"/></label>
        <label>Role<select className="mt-1 block w-full rounded border bg-background p-2" name="role" defaultValue={target?.role??'viewer'}>
          <option value="viewer">Viewer</option><option value="auditor">Auditor</option>
          {target&&<option value="disabled">Disable permanently and revoke sessions</option>}
        </select></label>
      </>}
      {(action==='create'||(action==='confirm'&&replace))&&<label>{manage?'Initial password':'Choose your own new password'}<Input required name="newPassword" type="password" minLength={12} autoComplete="new-password"/></label>}
      <label>Your current password<Input required name="password" type="password" autoComplete="current-password"/></label>
      {action!=='enroll'&&<label>Fresh authenticator code<Input name="code" type="text" inputMode="numeric" pattern="[0-9]{6}" required autoComplete="one-time-code"/></label>}
      {error&&<Alert variant="destructive">{error}</Alert>}
      {notice&&<p role="status">{notice}</p>}
      <Button type="submit" disabled={busy}>{({create:'Create member',role:'Apply role and revoke sessions',enroll:'Get setup key',confirm:'Verify and enable MFA'})[action]}</Button>
      {target&&<Button type="button" variant="outline" onClick={()=>setTarget(undefined)}>Cancel</Button>}
    </form>
  </section>
}

export function ObserverPage({account}:{account:Account}) {
  const health=useQuery({queryKey:['observer',account.username],queryFn:()=>apiFetch<HealthSample>('/api/observer'),
    enabled:!!account.mfa,refetchInterval:30000,retry:false,gcTime:0})
  const [failed,setFailed]=useState(false)
  return <main className="page narrow-page">
    <header className="flex items-center justify-between"><h1>{account.username} · {account.role}</h1>
      <Button variant="outline" onClick={async()=>{try{await apiFetch('/api/session',{method:'DELETE'});window.location.replace('/login')}catch{setFailed(true)}}}>Sign out</Button></header>
    {failed&&<Alert variant="destructive">Sign-out could not be confirmed. Reload the page.</Alert>}
    {!account.mfa?<AccessPanel account={account}/>:<>
      {health.isError&&<Alert variant="destructive">Cluster sample unavailable.</Alert>}
      <ClusterHealth data={{readOnly:true,health:health.isError?undefined:health.data,busy:false,ssh:false,cluster:'',nodes:[]}}/>
      {account.role==='auditor'&&<a className="underline" href="/api/observer?view=audit&download=1" download>Export latest 500 audit events</a>}
    </>}
  </main>
}
