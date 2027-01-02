import { useState, type FormEvent } from 'react'
import { useQuery } from '@tanstack/react-query'
import { apiFetch } from '../../api/client'
import type { SessionResponse } from '../../api/session'
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from '@/components/ui/card'
import { Button } from '../../components/ui/button'
import { Input } from '../../components/ui/input'
import { Alert } from '../../components/ui/alert'
import { ClusterHealth, type HealthSample } from '../ha/ClusterHealth'

type Scope = { id:string; name:string; role:string; kind:'compose'|'cluster' }
type Member = { username: string; role: string; mfa: boolean; revision:number; grants:Scope[] }
type Account = Pick<SessionResponse, 'role' | 'mfa' | 'username'>
const selectStyle='h-9 w-full rounded-md border border-input bg-background px-3'
function useProjects(account:Account) {
  return useQuery({queryKey:['observer-projects',account.username],gcTime:0,retry:false,enabled:!!account.mfa,
    queryFn:()=>apiFetch<Scope[]>('/api/observer?view=projects')})
}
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
  const projects=useProjects(account)
  const [scope,setScope]=useState('')
  const selected=scope||projects.data?.[0]?.id||''
  const grant=target?.grants?.find(g=>g.id===selected)
  const [editingRole,setEditingRole]=useState(false)
  const action = manage ? target ? editingRole?'role':'grant' : 'create' : seed ? 'confirm' : 'enroll'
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
      const result = await apiFetch<{value:string}>('/api/access', {method:'POST',body:JSON.stringify({...fields,action,revision:target?.revision})})
      form.reset()
      if (action === 'enroll') setSeed(result.value)
      else if (action === 'confirm') { setSeed(''); setRescue(result.value) }
      else { setTarget(undefined); setNotice('Access updated.'); await members.refetch() }
    } catch (reason) {
      setError(reason instanceof Error ? reason.message : 'Access update failed.')
    } finally { setBusy(false) }
  }
  if (rescue) return <Card className="mt-4">
    <CardHeader>
      <CardTitle><h2>Save your one-time recovery code</h2></CardTitle>
      <CardDescription>Keep this code offline. All sessions have been signed out. Use a new authenticator code at your next sign-in.</CardDescription>
    </CardHeader>
    <CardContent className="space-y-3">
      <code className="block break-all select-all rounded bg-muted p-3">{rescue}</code>
      <a className="underline" href="/login">I saved the code. Sign in again</a>
    </CardContent>
  </Card>
  return <Card className="mt-4">
    <CardHeader>
      <CardTitle><h2>{manage ? 'Team access · MFA enabled' : 'Set up an authenticator'}</h2></CardTitle>
      {manage && <CardDescription>Grant access per project. Viewers can see health. Auditors can also export audit history where granted. Members must replace their initial password and enroll in MFA.</CardDescription>}
    </CardHeader>
    <CardContent className="space-y-4">
      {manage && <>
        {projects.isError&&<Alert variant="destructive">Project directory unavailable. Reload before changing access.</Alert>}
        {members.isError && <Alert variant="destructive">Unable to load accounts.</Alert>}
        {members.data?.map(m=><div key={m.username} className="flex flex-wrap items-center justify-between gap-2 border-b py-2 text-sm">
          <strong>{m.username}</strong><span>{m.role} · {m.mfa?'MFA enabled':'Enrollment pending'}</span>
          {['viewer','auditor'].includes(m.role)&&<>
            <span>{m.grants?.map(g=>(projects.data?.find(p=>p.id===g.id)?.name??g.id)+' · '+g.role).join(', ')||'No projects'}</span>
            <Button variant="outline" size="sm" onClick={()=>{setEditingRole(false);setTarget(m);setScope('');setError('');setNotice('')}}>Edit {m.username}</Button>
          </>}
        </div>)}
        <h3>{target ? 'Change access for '+target.username : 'Add a member'}</h3>
        {target&&<Button variant="outline" size="sm" onClick={()=>setEditingRole(v=>!v)}>{editingRole?'Edit project access':'Change account role or disable'}</Button>}
      </>}
      {seed && <div className="space-y-2 text-sm"><p>Add this setup key to your authenticator for {account.username}. Choose time-based codes. The key expires in 10 minutes.</p>
        <code className="block break-all select-all rounded bg-muted p-3">{seed}</code></div>}
      <form key={action+target?.username} className="grid max-w-md gap-4 [&_label]:grid [&_label]:gap-2 [&_button]:h-auto [&_button]:min-h-8 [&_button]:whitespace-normal" onSubmit={submit}>
        {manage && <>
          <label>Username<Input name="username" required defaultValue={target?.username} readOnly={!!target} autoComplete="off"/></label>
          {action!=='role'&&<label>Project<select name="project" className={selectStyle} required value={selected} onChange={e=>setScope(e.target.value)}>
            {!projects.data?.length&&<option value="">No available projects</option>}
            {projects.data?.map(p=><option key={p.id} value={p.id}>{p.name} · {p.kind}</option>)}
          </select></label>}
          {action==='role'&&<p>Changing the account role revokes all sessions. Promotion leaves project grants unchanged. Demotion removes audit access everywhere.</p>}
          <label>{action==='grant'?'Project access':'Account role'}<select key={selected} className={selectStyle} name="role" defaultValue={action==='grant'?grant?.role??'viewer':target?.role??'viewer'}>
            <option value="viewer">Viewer</option>{(action!=='grant'||target?.role==='auditor')&&<option value="auditor">Auditor</option>}
            {action==='role'&&<option value="disabled">Disable permanently and revoke sessions</option>}
            {action==='grant'&&grant&&<option value="none">Revoke access to this project</option>}
          </select></label>
        </>}
        {(action==='create'||(action==='confirm'&&replace))&&<label>{manage?'Initial password':'Choose your own new password'}<Input required name="newPassword" type="password" minLength={12} autoComplete="new-password"/></label>}
        <label>Your current password<Input required name="password" type="password" autoComplete="current-password"/></label>
        {action!=='enroll'&&<label>Fresh authenticator code<Input name="code" type="text" inputMode="numeric" pattern="[0-9]{6}" required autoComplete="one-time-code"/></label>}
        {error&&<Alert variant="destructive">{error}</Alert>}
        {notice&&<p role="status">{notice}</p>}
        <Button type="submit" disabled={busy||((action==='grant'||action==='create')&&!selected)}>{({create:'Create member',grant:'Apply project access and revoke sessions',role:'Apply role and revoke sessions',enroll:'Get setup key',confirm:'Verify and enable MFA'})[action]}</Button>
        {target&&<Button type="button" variant="outline" onClick={()=>setTarget(undefined)}>Cancel</Button>}
      </form>
    </CardContent>
  </Card>
}

export function ObserverPage({account}:{account:Account}) {
  const [id,select]=useState('')
  const projects=useProjects(account)
  const current=projects.data?.find(p=>p.id===id)??projects.data?.[0]
  const path='/api/observer?project='+encodeURIComponent(current?.id??'')
  const health=useQuery({queryKey:['observer',account.username,current?.id],queryFn:()=>apiFetch<HealthSample|{status:string;health:string;updatedAt:string}>(path),
    enabled:!!account.mfa&&!!current,refetchInterval:30000,retry:false,gcTime:0})
  const [failed,setFailed]=useState(false)
  return <main className="page narrow-page space-y-5" data-density="dashboard">
    <header className="page-heading flex-wrap"><h1>{account.username} · {account.role}</h1>
      <Button variant="outline" onClick={async()=>{try{await apiFetch('/api/session',{method:'DELETE'});window.location.replace('/login')}catch{setFailed(true)}}}>Sign out</Button></header>
    {account.role==='enrollment'&&<p className="text-sm text-muted-foreground">Your administrator account requires MFA. Set up an authenticator and sign in again to continue.</p>}
    {failed&&<Alert variant="destructive">Sign-out could not be confirmed. Reload the page.</Alert>}
    {!account.mfa?<AccessPanel account={account}/>:<>
      {projects.isError&&<Alert variant="destructive">Project access unavailable. Sign in again.</Alert>}
      {projects.data?.length===0&&<p>No projects have been assigned to your account.</p>}
      {current&&<label>Project<select value={current.id} className={selectStyle} onChange={e=>select(e.target.value)}>
        {projects.data?.map(p=><option key={p.id} value={p.id}>{p.name} · {p.role}</option>)}
      </select></label>}
      {health.isError&&<Alert variant="destructive">Project sample unavailable.</Alert>}
      {current&&!health.isError&&health.data&&('updatedAt' in health.data?
        <section className="my-5 space-y-2 rounded-xl border p-5"><h2>{current.name}</h2><p>{health.data.status} · {health.data.health}</p><p>Last recorded update {health.data.updatedAt}</p></section>:
        <ClusterHealth data={{readOnly:true,health:health.data,busy:false,ssh:false,cluster:'',nodes:[]}}/>)}
      {current?.role==='auditor'&&<a className="underline" href={path+'&view=audit&download=1'} download>Export latest 500 audit events</a>}
    </>}
  </main>
}
