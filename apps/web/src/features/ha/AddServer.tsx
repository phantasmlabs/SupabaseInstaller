import { useQuery, useQueryClient } from '@tanstack/react-query'
import { Badge } from '@/components/ui/badge'
import { Check, ChevronRight, Cloud, RefreshCw, Search, Terminal, Info, LoaderCircle, Plus, Server, Unlink } from 'lucide-react'
import { useState, type FormEvent } from 'react'
import { APIError, apiFetch } from '@/api/client'
import { Button } from '@/components/ui/button'
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'
import { Credentials, readKey } from './SSHDeploy'

import { serverCandidates, useCloudInventory } from './serverCandidates'
import './AddServer.css'
import { RolePicker, RoleSummary, roleEnabled, type Starter, type Member, type Role } from './StarterRoles'
import type { Snapshot } from './ElasticPanel'
type Plan = {
  provider: 'ssh'; role?: Role; approval: string; expires: number
  host?: string; port?: number; user?: string; fingerprint?: string
}
export type ProjectServersState = {
  control?: {protocol:number; release:string; features:string[]}
  readOnly?: boolean
  health?: import('./ClusterHealth').HealthSample
  runtimeState?: 'running' | 'stopped' | 'deleted'
  busy: boolean; ssh: boolean; cluster: string
  starter?: Starter
  nodes: (Member & { uid?:string; drainable?:boolean; removable?:boolean; ip: string; ready: boolean; schedulable?: boolean; workloads?: Snapshot['nodes'][number]['workloads'] })[]
  plan?: Plan; phase?: 'idle' | 'planned' | 'joining' | 'joined' | 'failed' | 'draining' | 'drained'
  haStage?: 'mixed' | 'witness' | 'entry' | 'complete'
  progress?: string; resumeUID?:string
  error?: string; fingerprint?: string
}
type State = ProjectServersState
export const projectServersEndpoint = (id:string) => '/api/projects/' + encodeURIComponent(id) + '/servers'
export function useProjectServers(projectId?: string, cluster?: string) {
  return useQuery({
    queryKey: ['project-servers',projectId], retry: false, gcTime: 0, enabled: !!projectId,
    queryFn: async ({ signal }) => {
      const data = await apiFetch<State>(projectServersEndpoint(projectId!), { signal })
      if (!data.cluster || (cluster && data.cluster !== cluster) || !Array.isArray(data.nodes)) throw new Error('Cluster identity changed.')
      return data
    },
    refetchInterval: q => q.state.data?.busy || q.state.data?.phase === 'joining' || q.state.data?.starter?.entry?.phase === 'deploying' ? 2500 : 15000,
  })
}
type Candidate = {id:string; name:string; ip:string}
type Props = { candidate?:Candidate; projectId: string; name: string; state: ReturnType<typeof useProjectServers> }

export function AddServer({ projectId, name, state, candidate, cloud, onClose }: Props & { cloud?:boolean; onClose?:()=>void }) {
  const [open, setOpen] = useState(!!onClose)
  return <Dialog open={open} onOpenChange={onClose ?? setOpen}>
    {!onClose && <Button variant={candidate?'outline':'default'} size={candidate?'sm':'default'} disabled={state.data?.readOnly || state.data?.busy || !!state.data?.resumeUID} onClick={() => setOpen(true)}>
      <Plus />{candidate?'Join project':'Add Server'}
    </Button>}
    <DialogContent className="cc-modal">
      <DialogHeader>
        <span className="cc-icon"><Server /></span>
        <DialogTitle>{candidate?'Join '+name:'Add Server'}</DialogTitle>
        <DialogDescription>Connect an existing server to <strong>{name}</strong> via SSH.</DialogDescription>
      </DialogHeader>
      {open && (cloud && !candidate
        ? <ServerPicker close={onClose ?? (()=>setOpen(false))} projectId={projectId} state={state}/>
        : <JoinForm close={onClose ?? (()=>setOpen(false))} candidate={candidate} projectId={projectId} state={state} />)}
    </DialogContent>
  </Dialog>
}

type JoinProps = Omit<Props,'name'> & { close:()=>void; chooseAgain?:()=>void }

function ServerPicker({projectId,state,close}:JoinProps) {
  const inventory = useCloudInventory()
  const [manual, setManual] = useState(state.data?.phase === 'planned')
  const [filter,setFilter] = useState('')
  const [selected,select] = useState<Candidate>()
  const cloud = inventory.data
  const rows = serverCandidates(cloud,state)
  const current = selected && rows.find(({host})=>host.id===selected.id && host.ip===selected.ip)
  const chooseAgain = () => select(undefined)
  if (selected && !state.data?.busy) {
    if (inventory.isError || !current || current.reason) return <>
      <p className="cc-message" role="alert">This server is no longer available. Check the latest inventory.</p>
      <div className="cc-foot"><Button variant="outline" onClick={chooseAgain}>Back to servers</Button></div>
    </>
    return <JoinForm projectId={projectId} state={state} candidate={current.host} close={close} chooseAgain={chooseAgain}/>
  }
  if (state.data?.busy)
    return <JoinForm projectId={projectId} state={state} close={close}/>
  const matches = filter ? serverCandidates(cloud,state,filter) : rows
  return <>
    <div className="sp-source" role="group" aria-label="Server source">
      <button aria-pressed={!manual} onClick={()=>setManual(false)}><Cloud/>Existing servers</button>
      <button aria-pressed={manual} onClick={()=>setManual(true)}><Terminal/>Manual SSH</button>
    </div>
    {manual ? <JoinForm projectId={projectId} state={state} close={close}/> : <>
      <div className="sp-list">
        <div className="sp-toolbar">
          <span>Alibaba Cloud {cloud?.region && <span>· {cloud.region}</span>}</span>
          <button aria-label="Refresh servers" title="Refresh servers" disabled={inventory.isFetching} onClick={()=>inventory.refetch()}>
            <RefreshCw className={inventory.isFetching?'animate-spin':''}/>
          </button>
        </div>
        {inventory.isPending ? <p role="status">Loading servers…</p> :
          inventory.isError || cloud?.inventoryError ? <p role="alert">Inventory unavailable. Refresh or use Manual SSH.</p> :
          !cloud?.connected ? <p>Connect Alibaba Cloud to list servers, or use Manual SSH.</p> :
          !rows.length ? <p>No servers in this region. Use Manual SSH to enter a private address.</p> : <>
          <div className="sp-search"><Search/><Input type="search" aria-label="Search servers" placeholder="Search by name, ID or private IP" value={filter} onChange={e=>setFilter(e.target.value)}/></div>
          <div className="sp-rows">
            {matches.sort((a,b)=>Number(!!a.reason)-Number(!!b.reason)).map(({host,reason})=>
              <button key={host.id} disabled={!!reason} onClick={()=>select(host)}>
                <Server/>
                <span><strong>{host.name || host.id}</strong><span>{host.ip || 'No private IP'} · {host.zone}</span>
                {host.name && <code>{host.id}</code>}</span>
                {reason ? <small>{reason}</small> : <ChevronRight/>}
              </button>)}
            {!matches.length && <p role="status">No matching servers.</p>}
          </div>
        </>}
      </div>
      <div className="cc-foot"><Button variant="outline" onClick={close}>Cancel</Button></div>
    </>}
  </>
}

function JoinForm({ projectId, state, candidate, close, chooseAgain }: JoinProps) {
  const path = projectServersEndpoint(projectId)
  const key = ['project-servers', projectId]
  const client = useQueryClient()
  const [role, setRole] = useState<Role>(state.data?.plan?.role && !candidate ? state.data.plan.role : 'worker')
  const [editing, edit] = useState(!!candidate)
  const [candidatePlan,setCandidatePlan] = useState<string>()
  const [verified, verify] = useState<{host:string; port:number; fingerprint:string}>()
  const fingerprint = verified?.fingerprint
  const [pending, setPending] = useState(false)
  const [error, setError] = useState('')
  const data = state.data
  if (state.isError) return <p role="alert">Unable to verify the cluster. <Button variant="outline" onClick={() => state.refetch()}>Retry</Button></p>
  if (!data) return <p role="status">Checking cluster…</p>
  const busy = data.busy || data.phase === 'joining'
  const review = !editing && (!candidate || (data.plan?.host === candidate.ip && candidatePlan === data.plan.approval)) && data.phase === 'planned' && data.plan?.provider === 'ssh' ? data.plan : undefined
  const valid = (plan: Plan) => !!plan.approval && plan.expires * 1000 > Date.now() &&
    data.ssh && roleEnabled(plan.role ?? 'worker', data.starter) && !!plan.fingerprint && !!plan.host && !!plan.port && !!plan.user
  async function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (pending || busy || (!review && !roleEnabled(role, data?.starter))) return
    const form = event.currentTarget
    const fields = new FormData(form)
    const host = String(fields.get('host')).trim()
    const port = Number(fields.get('port'))
    setPending(true)
    setError('')
    try {
      if (review && !valid(review)) throw new APIError(400,'STALE','Preview a fresh plan before adding this server.')
      if (verified && (host !== verified.host || port !== verified.port)) {
        verify(undefined)
        throw new APIError(400, 'HOST_CHANGED', 'Check the fingerprint again for this address.')
      }
      const scan = !review && !fingerprint
      // Only send key material in the immediate request, never in query or mutation caches.
      const privateKey = !scan ? (await readKey(form)).trim().replace(/\r\n?/g,'\n') : undefined
      if (privateKey && (/^ssh-|^ecdsa-|^-----BEGIN .*PUBLIC KEY-----/.test(privateKey) || /ENCRYPTED PRIVATE KEY|Proc-Type: 4,ENCRYPTED/.test(privateKey)))
        throw new APIError(400,'INVALID_KEY_FILE','Choose the matching unencrypted private key (.pem or OpenSSH).')
      const command = review ? { action:'apply', approval:review.approval, privateKey } :
        scan ? { action:'fingerprint', host, port } :
        { action:'plan', provider:'ssh', ...(role === 'worker' ? {} : {role}), host, port, user:String(fields.get('user')).trim(), fingerprint, privateKey }
      const result = await apiFetch<State>(path, { method:'POST', body:JSON.stringify(command) })
      if (scan) {
        if (!result.fingerprint || !/^SHA256:[a-zA-Z0-9+/]{43}$/.test(result.fingerprint)) throw new Error()
        verify({host,port,fingerprint:result.fingerprint})
      } else {
        if (result.cluster !== data?.cluster || !Array.isArray(result.nodes)) throw new Error()
        if (!review && (!result.plan || (result.plan.role ?? 'worker') !== role))
          throw new APIError(409, 'ROLE_CHANGED', 'The server role changed. Check the topology and preview again.')
        await client.cancelQueries({ queryKey:key })
        client.setQueryData(key, result)
        setCandidatePlan(result.plan?.approval)
        edit(false)
        verify(undefined)
      }
    } catch (e) {
      setError(e instanceof APIError ? e.message : 'Request not confirmed. Check the cluster before trying again.')
      void state.refetch()
    } finally {
      const file = form.elements.namedItem('privateKey')
      if (file instanceof HTMLInputElement) file.value = ''
      setPending(false)
    }
  }
  const stage = review ? 2 : fingerprint ? 1 : 0
  const back = () => { edit(true); setError(''); verify(undefined) }
  return <>
    <ol className="cc-steps" aria-label="Setup progress">
      {['Connect','Verify','Review'].map((step,i)=><li key={step} aria-current={i===stage?'step':undefined} data-done={i<stage}>
        <span>{i<stage?<Check size={13}/>:i+1}</span>{step}
      </li>)}
    </ol>
    {(error || data.error) && <p className="cc-alert" role="alert">{error || data.error}</p>}
    {busy ? <p className="cc-message" role="status">{data.phase==='draining'?'Draining worker…':'Adding server…'} You can close this window and check back later.</p> :
      !data.ssh ? <p className="cc-message">SSH is unavailable for this project.</p> :
      <form key={review?.approval || 'connect'} autoComplete="off" onSubmit={submit}>
        <fieldset disabled={pending} className="cc-body">
          {candidate && <div className="cc-summary"><strong>{candidate.name}</strong><code>{candidate.id} · {candidate.ip}</code></div>}
          {review ? <>
            <div className="cc-summary"><strong>{review.user}@{review.host}:{review.port}</strong><code>{review.fingerprint}</code></div>
            <RoleSummary role={review.role ?? 'worker'}/>
            {review.role === 'witness' && <p className="text-xs text-muted-foreground">{data.starter?.standby
              ? 'Keep both data servers online. Automatic failover starts after quorum and replication checks pass.'
              : 'Keep the primary and witness online. Both votes are required until a third voter joins. Add a DB standby or mixed node next.'}</p>}
            {(review.role === 'standby' || review.role === 'mixed') && <p className="text-xs text-muted-foreground">
              Allow a maintenance window for replication setup. {data.starter?.witness
                ? 'Keep all three servers online while the standby catches up.'
                : 'Both servers must stay online for writes. Automatic failover stays off until you add an independent witness and health checks pass.'}
            </p>}
            {data.progress && <p role="status" className="text-xs text-muted-foreground">{data.progress}</p>}
            {valid(review) ? <>
              <Credentials storage={false}/>
              <label className="cc-confirm"><input type="checkbox" required/>{review.role === 'standby' || review.role === 'mixed'
                ? 'Authorize this server for control plane access, install K3s and replicate the project database.'
                : review.role === 'witness' ? 'Install K3s and authorize this witness for control plane access.'
                : 'Install K3s and join this server to the cluster.'}</label>
            </> : <p role="alert">Plan expired or unavailable. Preview a new plan.</p>}
          </> : <>
            {data.starter && (fingerprint ? <RoleSummary role={role}/> : <RolePicker starter={data.starter} role={role} change={setRole}/>)}
            {!roleEnabled(role, data.starter) && <p role="alert">This role is no longer available. Check the topology and select another role.</p>}
            <div className="cc-host" onChange={()=>verify(undefined)}>
              <label>Server IPv4<Input name="host" required defaultValue={candidate?.ip} readOnly={!!candidate} placeholder="10.0.0.12" /></label>
              <label>SSH port<Input name="port" type="number" min={1} max={65535} required defaultValue={22} /></label>
              <label>SSH user<Input name="user" required defaultValue="root" /></label>
            </div>
            {fingerprint ? <>
              <div className="cc-summary"><strong>Ed25519 fingerprint</strong><code>{fingerprint}</code>
                <span>Compare on the server using</span><code>ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub</code>
              </div>
              <label className="cc-confirm"><input type="checkbox" required/>I verified this Ed25519 fingerprint in a trusted server console.</label>
              <Credentials storage={false} hint="Select the matching unencrypted PEM or OpenSSH key. The file is cleared after each request, including failed checks."/>
            </> : <div className="cc-hint"><Info/><div><strong>Server requirements</strong>
              <p>Use Ubuntu x86_64. SSH requires root or passwordless sudo on the private network.</p>
              {role !== 'worker' && <p>Use a dedicated server. Manager authorizes its verified SSH identity when you join the cluster.</p>}
              <p>Memory and free disk space are checked during preview.</p>
            </div></div>}
          </>}
        </fieldset>
        <div className="cc-foot">
          <Button type="button" variant="outline" disabled={pending} onClick={review || fingerprint ? back : chooseAgain ?? close}>
            {review ? candidate?'Start over':'Change server' : fingerprint || chooseAgain?'Back':'Cancel'}
          </Button>
          {(!review || valid(review)) && <Button type="submit" disabled={pending || (!review && !roleEnabled(role, data.starter))}>
            {pending?'Checking…':review?'Join cluster':fingerprint?'Preview plan':'Check fingerprint'}
          </Button>}
        </div>
      </form>}
  </>
}

export function WorkerActions({ projectId, state, node }: Omit<Props,'name'> & {node:State['nodes'][number]}) {
  const [pending,setPending] = useState(false)
  const [open,setOpen] = useState(false)
  const [failed,setFailed] = useState(false)
  const client = useQueryClient()
  if (!node.uid || node.control || (node.role && node.role !== 'worker')) return null
  const resume=state.data?.phase==='failed' && state.data.resumeUID===node.uid
  if (state.data?.phase==='draining') return (node.removable || node.drainable)
    ? <p className="p-3 text-sm">{node.name} · {node.ip}</p> : null
  if (!resume && node.ready && node.drainable) return <DrainWorker node={node} state={state} projectId={projectId}/>
  if (!resume && (!node.removable || node.ready)) return null
  async function forget() {
    if (pending || !open) return
    setPending(true)
    setFailed(false)
    try {
      const result = await apiFetch<State>(projectServersEndpoint(projectId),{method:'POST',body:JSON.stringify({
        action:resume?'drainFinish':'forgetReleased',node:node.name,uid:node.uid,host:node.ip,
      })})
      const resuming=resume && result.phase==='draining' && result.busy
      if (result.cluster !== state.data?.cluster || !Array.isArray(result.nodes) || (!resuming && result.nodes.some(n=>n.uid===node.uid))) throw new Error()
      const queryKey=['project-servers',projectId]
      await client.cancelQueries({queryKey})
      client.setQueryData(queryKey,result)
    } catch {
      setFailed(true)
      void state.refetch()
    } finally { setPending(false) }
  }
  return <div className="flex flex-wrap items-center gap-3 rounded-lg border border-destructive/20 bg-destructive/5 px-3 py-2.5 text-sm">
    <Server className="size-4 text-destructive" />
    <div className="min-w-0 flex-1">
      <div className="flex flex-wrap items-center gap-2"><strong className="break-all font-medium">{node.name}</strong><Badge variant="destructive">{resume?'Removal pending':'Offline'}</Badge></div>
      <p className="mt-1 text-xs text-muted-foreground">Worker · <span className="font-mono">{node.ip}</span></p>
    </div>
    <Button variant="outline" size="sm" disabled={pending || state.data?.readOnly || state.data?.busy || state.isError || (!resume && !!state.data?.resumeUID)} onClick={()=>{setFailed(false);setOpen(true)}}>
      <Unlink />{resume?'Retry removal':'Remove node'}
    </Button>
    <Dialog open={open} onOpenChange={value=>{if(!pending)setOpen(value)}}>
      <DialogContent className="sm:max-w-md">
        <DialogHeader>
          <DialogTitle>{resume?'Finish removing this worker?':'Remove offline node?'}</DialogTitle>
          <DialogDescription>{resume?'The agent has stopped. Retry the final cluster checks and remove its record.':'Only remove this record if the server has already been released.'} This action does not delete a cloud instance or stop billing.</DialogDescription>
        </DialogHeader>
        <div className="rounded-lg border bg-muted/40 p-3 text-sm">
          <p className="break-all font-medium">{node.name}</p>
          <p className="mt-1 font-mono text-xs text-muted-foreground">{node.ip}</p>
        </div>
        {failed && <p role="alert" className="text-sm text-destructive">Could not confirm removal. Check node identity, workloads and attached storage before retrying.</p>}
        <div className="flex justify-end gap-2">
          <Button variant="outline" disabled={pending} onClick={()=>setOpen(false)}>Cancel</Button>
          <Button variant="destructive" disabled={pending} onClick={forget}>{pending ? 'Checking dependencies…' : 'Confirm removal'}</Button>
        </div>
      </DialogContent>
    </Dialog>
  </div>
}

export function ServerProgress({state}:{state:Props['state']}) {
  const data = state.data
  if (!data || state.isError) return null
  const stage = data.haStage && {mixed:'1/3 · Mixed node', witness:'2/3 · Witness', entry:'3/3 · Private ingress', complete:'Elastic HA'}[data.haStage]
  if (data.haStage==='complete' && data.phase==='joined' && data.starter?.entry?.phase==='ready' &&
      data.starter.synchronous && data.starter.automatic)
    return <p role="status" className="text-sm text-primary">Elastic HA deployed. Synchronous replication, automatic failover and private ingress verified.</p>
  if (data.busy) return <div role="status" className="flex items-center gap-2 rounded-lg border bg-muted/50 p-3 text-sm">
    <LoaderCircle className="size-4 animate-spin"/>{stage && <strong>{stage}</strong>}{data.progress || (data.phase==='draining'?'Draining worker…':'Adding server…')}
  </div>
  if (data.phase==='failed') return <p className="text-sm text-destructive" role="alert">{stage && <strong>{stage} · </strong>}{data.error || 'Operation interrupted. Refresh the cluster before retrying.'}</p>
  if (data.phase==='drained') return <p role="status" className="text-sm text-primary">Worker removed. The server remains in your cloud account.</p>
  return null
}

function DrainWorker({node,state,projectId}:Omit<Props,'name'> & {node:State['nodes'][number]}) {
  const [open,setOpen] = useState(false)
  const [pending,setPending] = useState(false)
  const [error,setError] = useState('')
  const [verification,verify] = useState<{port:number;fingerprint:string}>()
  const client=useQueryClient()
  const blocked=pending || !!state.data?.resumeUID || state.isError || state.data?.busy || !state.data?.ssh
  function toggle(value:boolean) {
    if (pending) return
    verify(undefined)
    setError('')
    setOpen(value)
  }
  async function submit(e:FormEvent<HTMLFormElement>) {
    e.preventDefault()
    if (blocked || !node.uid || !node.drainable || !node.ready || node.control) return
    const form=e.currentTarget
    const fields=new FormData(form)
    const pin={node:node.name,uid:node.uid,host:node.ip,port:Number(fields.get('port'))}
    setPending(true)
    setError('')
    try {
      if (verification && verification.port!==pin.port) {
        verify(undefined)
        throw new Error()
      }
      const body=verification ? {action:'drain',...pin,user:String(fields.get('user')).trim(),fingerprint:verification.fingerprint,privateKey:await readKey(form)}
        : {action:'drainFingerprint',...pin}
      const result=await apiFetch<State>(projectServersEndpoint(projectId),{method:'POST',body:JSON.stringify(body)})
      if (!verification) {
        if (!result.fingerprint || !/^SHA256:[a-zA-Z0-9+/]{43}$/.test(result.fingerprint)) throw new Error()
        verify({port:pin.port,fingerprint:result.fingerprint})
        return
      }
      if (result.cluster!==state.data?.cluster || !Array.isArray(result.nodes)) throw new Error()
      const queryKey=['project-servers',projectId]
      await client.cancelQueries({queryKey})
      client.setQueryData(queryKey,result)
      verify(undefined)
      setOpen(false)
    } catch (err) {
      setError(err instanceof APIError?err.message:'Request not confirmed. Check cluster status before retrying.')
      void state.refetch()
    } finally {
      const file=form.elements.namedItem('privateKey')
      if (file instanceof HTMLInputElement) file.value=''
      setPending(false)
    }
  }
  return <div className="flex flex-wrap items-center gap-3 px-3 py-1 text-sm">
    <Server className="size-4 text-muted-foreground"/>
    <div className="min-w-0 flex-1">
      <strong className="break-all font-medium">{node.name}</strong>
      <p className="mt-1 text-xs text-muted-foreground">Worker · <span className="font-mono">{node.ip}</span></p>
    </div>
    <Badge variant="secondary">{node.schedulable===false?'Scheduling paused':'Ready'}</Badge>
    <Button variant="outline" size="sm" disabled={blocked} onClick={()=>toggle(true)}><Unlink/>Drain &amp; remove</Button>
    <Dialog open={open} onOpenChange={toggle}>
      <DialogContent className="max-h-[90dvh] overflow-y-auto break-words sm:max-w-lg">
        <DialogHeader>
          <DialogTitle>Drain and remove worker?</DialogTitle>
          <DialogDescription>Move REST and Edge Functions to the remaining nodes, verify readiness, then stop the worker agent. The server stays in your account and billing continues.</DialogDescription>
        </DialogHeader>
        <div className="rounded-lg border bg-muted/40 p-3 text-sm"><strong>{node.name}</strong>
          <p className="mt-1 font-mono text-xs text-muted-foreground">{node.ip}</p>
        </div>
        <form onSubmit={submit} autoComplete="off">
          <fieldset className="grid gap-3 text-sm" disabled={blocked}>
            <div className="grid grid-cols-2 gap-3" onChange={()=>verify(undefined)}>
              <label>SSH user<Input required name="user" defaultValue="root"/></label>
              <label>SSH port<Input required type="number" name="port" min={1} max={65535} defaultValue={22}/></label>
            </div>
            {verification && <>
              <code className="break-all">{verification.fingerprint}</code>
              <Credentials storage={false}/>
              <label className="flex items-start gap-2"><input className="mt-1" type="checkbox" required/>I verified the host fingerprint independently and want to remove this worker from the project.</label>
            </>}
            {error && <p role="alert" className="text-destructive">{error}</p>}
            <div className="flex justify-end gap-2">
              <Button type="button" variant="outline" onClick={()=>toggle(false)}>Cancel</Button>
              <Button type="submit" variant={verification?'destructive':'default'}>{pending?'Checking…':verification?'Confirm drain':'Check fingerprint'}</Button>
            </div>
          </fieldset>
        </form>
      </DialogContent>
    </Dialog>
  </div>
}
