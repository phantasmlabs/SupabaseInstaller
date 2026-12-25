import { useEffect, useState } from 'react'
import { healthBlocked } from './ClusterHealth'
import { ChevronDown, Eraser, Pause, Play, Plus, RefreshCw, RotateCw, SlidersHorizontal, Trash2 } from 'lucide-react'
import { toast } from 'sonner'
import { apiFetch } from '@/api/client'
import { Button } from '@/components/ui/button'
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuSeparator, DropdownMenuTrigger } from '@/components/ui/dropdown-menu'
import { Input } from '@/components/ui/input'
import { AddServer, projectServersEndpoint, type useProjectServers } from './AddServer'
import { ProjectScaling } from './ProjectScaling'

const actions = {
  stop: ['Stop Project', 'Scale application services to zero. Their replica counts are saved for the next start.'],
  start: ['Start Project', 'Start application services with their saved replica counts.'],
  restart: ['Restart Project', 'Restart application services one at a time. Connections may be interrupted.'],
  update: ['Update Supabase runtime', 'Update REST and Edge Runtime from the installed K3s release.'],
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
type Plan = {operation:Operation; approval?:string; count:number; updates?:Record<string,string>}

export function ClusterActions({projectId,name,state,cloud,refresh,refreshing}:Props) {
  const [dialog,setDialog] = useState<'add'|'scale'|Operation>()
  const close = () => setDialog(undefined)
  const live = state.isSuccess ? state.data : undefined
  const runtime = live?.runtimeState
  const inactive = runtime === 'stopped' || runtime === 'deleted'
  const protectedHA = !!live?.starter?.witness || live?.nodes.some(n=>n.role === 'witness')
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
  const disabled = blocked || !runtime || live?.phase === 'planned' || live?.phase === 'failed'
  return <>
    {inactive && <span role="status">{runtime === 'deleted' ? 'Soft-deleted' : 'Stopped'}</span>}
    <DropdownMenu>
      <DropdownMenuTrigger render={<Button variant="secondary" aria-label="Actions" />}>Actions <ChevronDown /></DropdownMenuTrigger>
      <DropdownMenuContent className="project-actions-menu" align="end" sideOffset={8}>
        <DropdownMenuItem onClick={refresh} disabled={refreshing}><RefreshCw /> Refresh</DropdownMenuItem>
        <DropdownMenuItem disabled={inactive || unsafe} onClick={()=>setDialog('scale')}><SlidersHorizontal /> Autoscaling</DropdownMenuItem>
        <DropdownMenuItem disabled={inactive || blocked} onClick={()=>setDialog('add')}><Plus /> Add Server</DropdownMenuItem>
        <DropdownMenuSeparator />
        {live && !live.busy && !runtime && <p className="px-3 py-2 text-xs text-muted-foreground">Check the lifecycle controller and project binding.</p>}
        {protectedHA && <p className="px-3 py-2 text-xs text-muted-foreground">Witness failover requires active services.</p>}
        {inactive
          ? <DropdownMenuItem disabled={disabled} onClick={()=>setDialog(runtime === 'deleted' ? 'restore' : 'start')}><Play /> {runtime === 'deleted' ? 'Restore Project' : 'Start Project'}</DropdownMenuItem>
          : <>
            <DropdownMenuItem disabled={disabled || protectedHA} onClick={()=>setDialog('stop')}><Pause /> Stop Project</DropdownMenuItem>
            <DropdownMenuItem disabled={disabled} onClick={()=>setDialog('restart')}><RotateCw /> Restart Project</DropdownMenuItem>
          </>}
        <DropdownMenuItem disabled={disabled || inactive} onClick={()=>setDialog('update')}><RefreshCw /> Update Supabase runtime</DropdownMenuItem>
        <DropdownMenuItem disabled={disabled} onClick={()=>setDialog('clean')}><Eraser /> Clean project workspace</DropdownMenuItem>
        {runtime !== 'deleted' && <>
          <DropdownMenuSeparator />
          <DropdownMenuItem disabled={disabled || protectedHA} variant="destructive" onClick={()=>setDialog('delete')}><Trash2 /> Delete Project</DropdownMenuItem>
        </>}
      </DropdownMenuContent>
    </DropdownMenu>
    {dialog === 'add' ? <AddServer {...{projectId,name,state,cloud}} onClose={close} />
      : dialog === 'scale' ? <ProjectScaling {...{projectId,name,refresh}} onClose={close} />
      : dialog && <Review {...{projectId,name,refresh,close,disabled}} operation={dialog} />}
  </>
}

function Review({projectId,name,refresh,close,operation:initial,disabled}: Pick<Props,'projectId'|'name'|'refresh'> & {
  close:()=>void; operation:Operation; disabled:boolean
}) {
  const [operation,setOperation] = useState(initial)
  const [plan,setPlan] = useState<Plan>()
  const [confirmation,setConfirmation] = useState('')
  const [busy,setBusy] = useState(false)
  const [error,setError] = useState('')
  const [label,description] = actions[operation]
  const [password,setPassword]=useState('')
  const reauth=['delete','services','rollback'].includes(operation)
  const deleting = operation === 'delete'
  async function submit() {
    setBusy(true)
    setError('')
    try {
      const body = plan ? {action:'lifecycleApply',operation,approval:plan.approval,adminPassword:reauth ? password : undefined,confirmation:deleting ? confirmation : undefined}
        : {action:'lifecyclePlan',operation}
      const {lifecycle} = await apiFetch<{lifecycle:Plan}>(projectServersEndpoint(projectId), {method:'POST',body:JSON.stringify(body)})
      if (lifecycle?.operation !== operation || (!plan && !lifecycle.approval)) throw new Error('Unable to verify the cluster response.')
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
      <DialogHeader>
        <DialogTitle>{label}</DialogTitle>
        <DialogDescription><strong>{name}</strong> · {description} Database, storage, configuration and function source are retained.</DialogDescription>
      </DialogHeader>
      {initial === 'update' && <label>Release scope
        <select className="block w-full rounded-md border bg-background p-2" value={operation} disabled={busy}
          onChange={event=>{setPassword('');setOperation(event.target.value as Operation);setPlan(undefined);setError('')}}>
          <option value="update">REST and Edge Runtime</option>
          <option value="services">PostgreSQL, Auth, Storage and Realtime</option>
          <option value="rollback">Roll back database and services</option>
        </select>
      </label>}
      {plan && <>
        <p role="status">{plan.count ? plan.count + (operation === 'clean' ? ' terminated pods' : ' application deployments') : 'No changes needed.'}</p>
        {Object.entries(plan.updates ?? {}).map(([role,image])=><code className="break-all" key={role}>{role} → {image}</code>)}
        {reauth && <label>Administrator password<Input type="password" autoComplete="current-password" value={password} onChange={e=>setPassword(e.target.value)}/></label>}
        {deleting && <label>Type {name} to confirm<Input value={confirmation} onChange={e=>setConfirmation(e.target.value)} /></label>}
      </>}
      {error && <p role="alert">{error}</p>}
      <div className="cc-foot">
        <Button variant="outline" disabled={busy} onClick={close}>Cancel</Button>
        <Button variant={deleting && plan ? 'destructive' : 'default'}
          disabled={busy || disabled || !!plan && (!plan.count || reauth && !password || deleting && confirmation !== name)} onClick={submit}>
          {busy ? 'Working…' : plan ? label : 'Preview changes'}
        </Button>
      </div>
    </DialogContent>
  </Dialog>
}
