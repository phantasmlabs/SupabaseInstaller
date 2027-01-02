import { useEffect, useState } from 'react'
import { healthBlocked } from './ClusterHealth'
import { ChevronDown, Eraser, Network, Pause, Play, Plus, Radio, RefreshCw, RotateCw, SlidersHorizontal, Trash2 } from 'lucide-react'
import { toast } from 'sonner'
import { apiFetch } from '@/api/client'
import { Button } from '@/components/ui/button'
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuSeparator, DropdownMenuTrigger } from '@/components/ui/dropdown-menu'
import { Input } from '@/components/ui/input'
import { AddServer, projectServersEndpoint, type useProjectServers } from './AddServer'
import { ProjectScaling } from './ProjectScaling'

const realtimeActions = {
  realtimeInspect: ['Inspect Realtime', 'Check members, certificate expiry and the event replay registration.'],
  realtimeRegister: ['Register event replay', 'Install the protected event log and replay functions in this project. Existing application tables stay intact.'],
  realtimePair: ['Enable two members', 'Drain the singleton and issue separate TLS credentials for the two registered hosts.'],
  realtimeMaintenance: ['Enter maintenance', 'Drain both members and serve Realtime from one instance on the writer host.'],
  realtimeResume: ['Resume two members', 'Verify the maintenance instance and restore two members with new TLS credentials.'],
  realtimeRenew: ['Renew member credentials', 'Drain both members, renew peer certificates and recheck replication slots before reopening.'],
  realtimeRepair: ['Repair Realtime', 'For idle CDC, wait for both temporary slots to close naturally. For a failed member, review the replacement before confirming.'],
  realtimeRecover: ['Recover interrupted change', 'Return an interrupted transition to a verified single instance.'],
  realtimeSingle: ['Return to one member', 'Restore the original singleton configuration and remove peer access.'],
}
const envoyActions = {
  envoyInspect: ['Inspect gateway', 'Check the two managed HTTPS gateways and their active and staged versions.'],
  envoyStage: ['Stage official Envoy', 'Validate the official configuration and TLS credentials on both hosts without switching traffic.'],
  envoyConfigure: ['Stage gateway settings', 'Validate a new Functions timeout budget. The change takes effect after a separate switch.'],
  envoySwitch: ['Switch to staged Envoy', 'Replace one HTTPS gateway at a time and verify the other gateway before proceeding.'],
  envoyRollback: ['Roll back gateway', 'Restore the previously verified gateway version on both hosts.'],
  envoyRestore: ['Restore original Nginx', 'Use the original managed Nginx configuration and verify HTTPS on each host.'],
}
const actions = {
  ...realtimeActions, ...envoyActions,
  stop: ['Stop Project', 'Scale application services to zero. Their replica counts are saved for the next start.'],
  start: ['Start Project', 'Start application services with their saved replica counts.'],
  restart: ['Restart Project', 'Restart application services one at a time. Connections may be interrupted.'],
  update: ['Update Supabase runtime', 'Update REST and Edge Runtime from the installed K3s release.'],
  appsRollback: ['Roll back REST and Edge Runtime', 'Restore the last verified REST and Edge Runtime images. Keep the current functions, variables and data.'],
  services: ['Upgrade database and services', 'Upgrade PostgreSQL, Auth, Storage and Realtime on a verified V3 topology. The installer backs up the database and temporarily pauses managed autoscaling. Expect temporary interruptions.'],
  rollback: ['Roll back database and services', 'Revert the last compatible service images. Keep current data and compatible schema migrations. Managed autoscaling pauses temporarily. Expect temporary interruptions.'],
  clean: ['Clean project workspace', 'Remove only completed and failed application pods, including their local logs. Running pods are untouched.'],
  delete: ['Delete Project', 'Soft-delete this project. Application services will go offline. You can restore them here.'],
  restore: ['Restore Project', 'Undo soft deletion and start application services with their saved replica counts.'],
}
type Operation = keyof typeof actions
type Props = {
  projectId:string; name:string; cloud?:boolean; state:ReturnType<typeof useProjectServers>
  refresh:()=>void; refreshing:boolean
}
type Plan = {operation:Operation; approval?:string; count:number; updates?:Record<string,string>; realtimeMaintenance?:boolean
  review?:{phase:string;members?:string[];registered?:boolean;parked?:boolean;idleCDC?:boolean;expires?:number;active?:string;candidate?:string;totalSeconds?:number;idleSeconds?:number}}

export function ClusterActions({projectId,name,state,cloud,refresh,refreshing}:Props) {
  const [dialog,setDialog] = useState<'add'|'scale'|Operation>()
  const close = () => setDialog(undefined)
  const live = state.isSuccess ? state.data : undefined
  const runtime = live?.runtimeState
  const inactive = runtime === 'stopped' || runtime === 'deleted'
  const protectedHA = !!live?.starter?.witness || !!live?.nodes.some(n=>n.role === 'witness')
  const h=live?.health
  const [,setClock]=useState(Date.now)
  useEffect(()=>{
    if (!h) return
    const id=window.setInterval(()=>setClock(Date.now()),5000)
    return ()=>window.clearInterval(id)
  },[h])
  const unsafe=!!live?.readOnly || (protectedHA && healthBlocked(live)) || !!h && (!!h.blocked || h.quorum==='failed' || Date.now()-h.at*1000>60000 || h.at*1000>Date.now()+5000 ||
    h.controller==='recorded' && !h.heartbeat || !!h.heartbeat && (Date.now()-h.heartbeat*1000>60000 || h.heartbeat*1000>Date.now()+5000) || h.controller==='busy'||h.controller==='vacant'||h.sync!==h.expected)
  const blocked = unsafe || !live || live.busy || !!live.resumeUID
  const control = live?.control
  const negotiated = control?.protocol === 1 && /^[a-f0-9]{64}$/.test(control.release) &&
    JSON.stringify(control.features) === JSON.stringify(['lifecycle','releases','realtime','envoy'])
  const disabled = blocked || !negotiated || !runtime || live?.phase === 'planned' || live?.phase === 'failed'
  const managedDisabled = blocked || !negotiated || inactive || live?.phase === 'planned' || live?.phase === 'failed'
  const witnessedSingle = protectedHA && live?.starter?.phase==='protected' && live.starter.automatic &&
    live.starter.synchronous && live.phase==='joined' && runtime==='running' && !managedDisabled &&
    h?.operations?.realtime?.phase==='single' && live.nodes.some(n=>n.role==='witness' && n.ready && n.name===live.starter?.witness)
  const mixed=live?.nodes.some(n=>n.role==='mixed')
  return <>
    {inactive && <span role="status">{runtime === 'deleted' ? 'Soft-deleted' : 'Stopped'}</span>}
    <DropdownMenu>
      <DropdownMenuTrigger render={<Button variant="secondary" aria-label="Actions" />}>Actions <ChevronDown /></DropdownMenuTrigger>
      <DropdownMenuContent className="project-actions-menu" align="end" sideOffset={8}>
        <DropdownMenuItem onClick={refresh} disabled={refreshing}><RefreshCw /> Refresh</DropdownMenuItem>
        <DropdownMenuItem disabled={inactive || unsafe} onClick={()=>setDialog('scale')}><SlidersHorizontal /> Autoscaling</DropdownMenuItem>
        <DropdownMenuItem disabled={inactive || blocked} onClick={()=>setDialog('add')}><Plus /> Add Server</DropdownMenuItem>
        <DropdownMenuSeparator />
        {live && !live.busy && <p className="px-3 py-2 text-xs text-muted-foreground">{negotiated
          ? `Project server + node guard · v1 · ${control.release.slice(0,8)}`
          : 'Project server and node guard not verified. Check the Installer version.'}</p>}
        {live && !live.busy && !runtime && <p className="px-3 py-2 text-xs text-muted-foreground">Check the lifecycle controller and project binding.</p>}
        {protectedHA && <p className="px-3 py-2 text-xs text-muted-foreground">Witness failover requires active services.</p>}
        {inactive
          ? <DropdownMenuItem disabled={disabled} onClick={()=>setDialog(runtime === 'deleted' ? 'restore' : 'start')}><Play /> {runtime === 'deleted' ? 'Restore Project' : 'Start Project'}</DropdownMenuItem>
          : <>
            <DropdownMenuItem disabled={disabled || protectedHA} onClick={()=>setDialog('stop')}><Pause /> Stop Project</DropdownMenuItem>
            <DropdownMenuItem disabled={disabled} onClick={()=>setDialog('restart')}><RotateCw /> Restart Project</DropdownMenuItem>
          </>}
        <DropdownMenuItem disabled={disabled || inactive} onClick={()=>setDialog('update')}><RefreshCw /> Update Supabase runtime</DropdownMenuItem>
        {mixed && (!protectedHA || witnessedSingle) && <DropdownMenuItem disabled={managedDisabled} onClick={()=>setDialog('realtimeInspect')}><Radio /> Realtime cluster</DropdownMenuItem>}
        {mixed && protectedHA && <DropdownMenuItem disabled={managedDisabled} onClick={()=>setDialog('realtimeRepair')}><Radio /> Resume idle CDC</DropdownMenuItem>}
        {mixed && live?.starter?.entry?.managed && protectedHA && <DropdownMenuItem disabled={managedDisabled} onClick={()=>setDialog('envoyInspect')}><Network /> Envoy gateway</DropdownMenuItem>}
        <DropdownMenuItem disabled={disabled} onClick={()=>setDialog('clean')}><Eraser /> Clean project workspace</DropdownMenuItem>
        {runtime !== 'deleted' && <>
          <DropdownMenuSeparator />
          <DropdownMenuItem disabled={disabled || protectedHA} variant="destructive" onClick={()=>setDialog('delete')}><Trash2 /> Delete Project</DropdownMenuItem>
        </>}
      </DropdownMenuContent>
    </DropdownMenu>
    {dialog === 'add' ? <AddServer {...{projectId,name,state,cloud}} onClose={close} />
      : dialog === 'scale' ? <ProjectScaling {...{projectId,name,refresh}} onClose={close} />
      : dialog && <Review key={control?.release+String(protectedHA)} witnessed={protectedHA} {...{projectId,name,refresh,close}} disabled={dialog==='realtimeInspect' && protectedHA ? !witnessedSingle : dialog in realtimeActions || dialog in envoyActions ? managedDisabled : disabled} operation={dialog} />}
  </>
}

function Review({projectId,name,refresh,close,operation:initial,disabled,witnessed}: Pick<Props,'projectId'|'name'|'refresh'> & {
  close:()=>void; operation:Operation; disabled:boolean; witnessed:boolean
}) {
  const [operation,setOperation] = useState(initial)
  const [plan,setPlan] = useState<Plan>()
  const [confirmation,setConfirmation] = useState('')
  const [busy,setBusy] = useState(false)
  const [error,setError] = useState('')
  const idleOnly=initial==='realtimeRepair'
  const [label,description] = idleOnly ? ['Resume idle CDC','Wait for both temporary slots to close naturally. Verify both original Realtime members before resuming the change stream.'] : actions[operation]
  const [password,setPassword]=useState('')
  const group=initial in realtimeActions ? realtimeActions : initial in envoyActions ? envoyActions : undefined
  const [total,setTotal]=useState('410')
  const [idle,setIdle]=useState('160')
  const configuring=operation==='envoyConfigure'
  const validBudget=!configuring || /^\d+$/.test(total) && /^\d+$/.test(idle) && +total>=410 && +total<=3600 && +idle>=160 && +idle<=+total
  const reauth=!!group || ['delete','update','appsRollback','services','rollback'].includes(operation)
  const changesJournal=initial==='update' || initial in realtimeActions && operation!=='realtimeRegister' && !plan?.review?.idleCDC
  const deleting = operation === 'delete'
  async function submit() {
    setBusy(true)
    setError('')
    try {
      const body = plan ? {action:'lifecycleApply',operation,approval:plan.approval,adminPassword:reauth ? password : undefined,confirmation:deleting ? confirmation : undefined}
        : {action:'lifecyclePlan',operation,...(configuring ? {envoyTotal:+total,envoyIdle:+idle} : {})}
      const {lifecycle} = await apiFetch<{lifecycle:Plan}>(projectServersEndpoint(projectId), {method:'POST',body:JSON.stringify(body)})
      if (lifecycle?.operation !== operation || (!plan && !lifecycle.approval) || (group && !lifecycle.review)) throw new Error('Unable to verify the cluster response.')
      if (idleOnly && !plan && lifecycle.review?.idleCDC!==true) throw new Error('Idle CDC recovery could not be verified. Check both members before retrying.')
      if (!plan) return setPlan(lifecycle)
      toast.success(label + ' completed')
      refresh()
      close()
    } catch (e) {
      setError((e as Error).message)
      setPlan(undefined)
      refresh()
    } finally { setBusy(false);setPassword('') }
  }
  return <Dialog open onOpenChange={open=>{if (!open && !busy) close()}}>
    <DialogContent className="cc-modal">
      <DialogHeader className="pr-6">
        <DialogTitle>{label}</DialogTitle>
        <DialogDescription><strong>{name}</strong> · {description} Database, storage, configuration and function source are retained.</DialogDescription>
      </DialogHeader>
      {group && !idleOnly && <label>{initial in realtimeActions ? 'Realtime action' : 'Gateway action'}
        <select className="block w-full rounded-md border bg-background p-2" value={operation} disabled={busy}
          onChange={event=>{setPassword('');setOperation(event.target.value as Operation);setPlan(undefined);setError('')}}>
          {Object.entries(group).filter(([key])=>!witnessed || initial!=='realtimeInspect' || ['realtimeInspect','realtimeRegister','realtimePair'].includes(key)).map(([key,[text]])=><option key={key} value={key}>{text}</option>)}
        </select>
      </label>}
      {configuring && <fieldset disabled={busy} className="grid grid-cols-2 gap-3">
        <label>Total timeout (s)<Input type="number" min="410" max="3600" value={total} onChange={e=>{setTotal(e.target.value);setPlan(undefined);setPassword('')}} /></label>
        <label>Idle timeout (s)<Input type="number" min="160" max={total} value={idle} onChange={e=>{setIdle(e.target.value);setPlan(undefined);setPassword('')}} /></label>
        {!validBudget && <p role="alert" className="col-span-2">Use 410–3600 seconds total and at least 160 seconds idle, up to the total timeout.</p>}
      </fieldset>}
      {initial === 'update' && <label>Release scope
        <select className="block w-full rounded-md border bg-background p-2" value={operation} disabled={busy}
          onChange={event=>{setPassword('');setOperation(event.target.value as Operation);setPlan(undefined);setError('')}}>
          <option value="update">REST and Edge Runtime</option>
          <option value="appsRollback">Roll back REST and Edge Runtime</option>
          <option value="services">PostgreSQL, Auth, Storage and Realtime</option>
          <option value="rollback">Roll back database and services</option>
        </select>
      </label>}
      {plan && <>
        {plan.review ? <div role="status" className="grid gap-1 rounded-md border p-3 text-sm">
          <strong>Current state · {plan.review.phase}{plan.review.parked && ' · Traffic closed'}</strong>
          {plan.review.members?.length ? <span>Hosts · {plan.review.members.join(', ')}</span> : null}
          {initial in realtimeActions && <span>Event replay · {plan.review.registered ? 'Registered' : 'Not registered'}</span>}
          {operation==='realtimeRepair' && <span>{plan.review.idleCDC ? 'Resume CDC without restarting either member.' : 'Rebuild the pair. Both members will restart.'}</span>}
          {plan.review.expires && <span>Renew before {new Date(plan.review.expires*1000).toLocaleString()}</span>}
          {plan.review.active && <code className="break-all">Active · {plan.review.active}</code>}
          {plan.review.candidate && <code className="break-all">Staged · {plan.review.candidate}</code>}
          {plan.review.totalSeconds && <span>Functions · {plan.review.totalSeconds}s total · {plan.review.idleSeconds}s idle</span>}
          {plan.count===0 && <span>No changes requested.</span>}
        </div> : <p role="status">{plan.count ? plan.count + (operation === 'clean' ? ' terminated pods' : ' application deployments') : 'No changes needed.'}</p>}
        {plan.realtimeMaintenance && <p>Both Realtime members will drain. Traffic stays closed until membership and CDC ownership are verified.</p>}
        {plan.updates?.postgres && <p>Disconnect Realtime clients first. Realtime will stop before PostgreSQL restarts and return after database verification.</p>}
        {changesJournal && plan.count>0 && <p className="text-sm text-muted-foreground">Verify the latest joint recovery point before applying. A Worker bound to the previous project revision will need fresh authorization.</p>}
        {Object.entries(plan.updates ?? {}).map(([role,image])=><code className="break-all" key={role}>{role} → {image}</code>)}
        {reauth && plan.count>0 && <label>Administrator password<Input type="password" autoComplete="current-password" value={password} onChange={e=>setPassword(e.target.value)}/></label>}
        {deleting && <label>Type {name} to confirm<Input value={confirmation} onChange={e=>setConfirmation(e.target.value)} /></label>}
      </>}
      {error && <p role="alert">{error}</p>}
      <DialogFooter>
        <Button variant="outline" disabled={busy} onClick={close}>Cancel</Button>
        <Button variant={deleting && plan ? 'destructive' : 'default'}
          disabled={busy || disabled || !validBudget || !!plan && (!plan.count || reauth && !password || deleting && confirmation !== name)} onClick={submit}>
          {busy ? 'Working…' : plan ? label : 'Preview changes'}
        </Button>
      </DialogFooter>
    </DialogContent>
  </Dialog>
}
