import { useQuery } from '@tanstack/react-query'
import { Layers, Minus, Plus, Server, SlidersHorizontal } from 'lucide-react'
import { useState, type FormEvent } from 'react'
import { apiFetch } from '@/api/client'
import { Button } from '@/components/ui/button'
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'

import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs'
import { ServerScaling } from './ServerScaling'
import './ProjectScaling.css'

type Policy = {
  restRps?:number; functionsActive?:number; enabled:boolean; minReplicas:number; maxReplicas:number; cpuPercent:number; maxWorkers:number; budgetCents:number
}
type Status = { policy:Policy; preview?:Policy & {approval:string; expires:number}; error?:string }
type Props = { projectId:string; name:string; refresh:()=>void }
const fields = ['restRps','functionsActive','enabled','minReplicas','maxReplicas','cpuPercent','maxWorkers','budgetCents'] as const
const matches = (a:Policy, b:Policy) => fields.every(k => a[k] === b[k])
const summary = (p:Policy) => p.enabled ? p.minReplicas+'–'+p.maxReplicas+' replicas · '+p.cpuPercent+'% CPU target'+(p.restRps?' · '+p.restRps+' REST req/s':'')+(p.functionsActive?' · '+p.functionsActive+' active functions':'') : 'Autoscaling off'

export function ProjectScaling({ projectId, name, refresh, onClose }: Props & {onClose?:()=>void}) {
  const [open,setOpen] = useState(!!onClose)
  return <Dialog open={open} onOpenChange={onClose ?? setOpen}>
    {!onClose && <Button variant="outline" onClick={() => setOpen(true)}><SlidersHorizontal />Autoscaling</Button>}
    <DialogContent className="cc-modal sm:max-w-lg">
      <DialogHeader className="pr-6">
        <DialogTitle>Autoscaling</DialogTitle>
        <DialogDescription><strong>{name}</strong> · Capacity settings</DialogDescription>
      </DialogHeader>
      {open && <Tabs defaultValue="app" className="scaling-tabs">
        <TabsList aria-label="Scaling scope">
          <TabsTrigger value="app"><Layers/>Application</TabsTrigger>
          <TabsTrigger value="servers"><Server/>Servers</TabsTrigger>
        </TabsList>
        <TabsContent value="app" keepMounted>
          <ScalingForm close={onClose ?? (()=>setOpen(false))} projectId={projectId} refresh={refresh} />
        </TabsContent>
        <TabsContent value="servers">
          <ServerScaling close={onClose ?? (()=>setOpen(false))} projectId={projectId} refresh={refresh} />
        </TabsContent>
      </Tabs>}
    </DialogContent>
  </Dialog>
}

function ScalingForm({ projectId, refresh, close }: Omit<Props,'name'> & {close:()=>void}) {
  const request = (body:object, signal?:AbortSignal) => apiFetch<Status>('/api/projects/'+encodeURIComponent(projectId)+'/servers',
    { method:'POST',body:JSON.stringify(body),signal })
  const status = useQuery({queryKey:['scaling-status',projectId],retry:false,gcTime:0,refetchOnWindowFocus:false,
    queryFn:({signal})=>request({action:'scalingStatus'},signal)})
  const [preview,setPreview] = useState<Status['preview']>()
  const [busy,setBusy] = useState(false)
  const [error,setError] = useState('')
  const [saved,setSaved] = useState<Policy>()
  const [dirty,setDirty] = useState(false)
  if (status.isPending) return <p className="cc-message" role="status">Checking autoscaling…</p>
  if (status.isError || !status.data.policy) return <p className="cc-message" role="alert">Autoscaling unavailable. <Button variant="outline" onClick={()=>status.refetch()}>Retry</Button></p>
  const current = saved ?? status.data.policy
  async function submit(event:FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (busy) return
    const f = new FormData(event.currentTarget)
    const policy = {restRps:Number(f.get('restRps'))||undefined,functionsActive:Number(f.get('functionsActive'))||undefined,enabled:f.has('enabled'),minReplicas:Number(f.get('minReplicas')),maxReplicas:Number(f.get('maxReplicas')),
      cpuPercent:Number(f.get('cpuPercent')),maxWorkers:0,budgetCents:0}
    setBusy(true)
    setError('')
    setPreview(undefined)
    try {
      if (policy.minReplicas > policy.maxReplicas) throw new Error('Minimum replicas cannot exceed maximum replicas.')
      if (preview) {
        if (!matches(policy,preview) || !(preview.expires*1000 > Date.now())) throw new Error('Preview this configuration again.')
        const result = await request({action:'scalingApply',approval:preview.approval})
        if (result.error || !result.policy || !matches(result.policy,policy)) throw new Error(result.error || 'Deployment not confirmed. Check the active policy.')
        setSaved(result.policy)
        setDirty(false)
        refresh()
      } else {
        const result = await request({action:'scalingPlan',...policy})
        if (result.error || !result.preview?.approval || !matches(result.preview,policy) || !(result.preview.expires*1000 > Date.now()))
          throw new Error(result.error || 'No matching preview. Check the settings and try again.')
        setPreview(result.preview)
      }
    } catch (e) {
      setError(e instanceof Error ? e.message : 'Check the active policy before retrying.')
    } finally { setBusy(false) }
  }
  const changed = () => { setDirty(true); setPreview(undefined); setError('') }
  return <form className="grid min-w-0 gap-5" key={JSON.stringify(current)} onSubmit={submit} onChange={changed}>
    <fieldset className="cc-body" disabled={busy}>
      <div className="cc-toggle">
        <div><label htmlFor="cc-enabled">Enable autoscaling</label>
          <p>Scale REST and Edge Functions on existing servers.</p></div>
        <input id="cc-enabled" type="checkbox" name="enabled" defaultChecked={current.enabled} />
      </div>
      <div className="cc-limits">
        <ReplicaInput label="Minimum replicas" name="minReplicas" initial={current.minReplicas} changed={changed}/>
        <ReplicaInput label="Maximum replicas" name="maxReplicas" initial={current.maxReplicas} changed={changed}/>
      </div>
      <CpuInput initial={current.cpuPercent}/>
      <details><summary className="cursor-pointer text-sm">Business metrics · optional</summary>
        <p className="my-2 text-xs text-muted-foreground">Each target is per Pod. Scaling uses the higher of CPU and business demand and pauses if either sample is missing. Preview requires the pressure adapter. Leave blank for CPU only.</p>
        <div className="grid grid-cols-2 gap-3">
          <label>REST requests/s<Input name="restRps" type="number" min={1} max={100000} defaultValue={current.restRps}/></label>
          <label>Active functions<Input name="functionsActive" type="number" min={1} max={100000} defaultValue={current.functionsActive}/></label>
        </div>
      </details>
      <div className="cc-policy" aria-live="polite">
        <div><span>Current</span><strong>{summary(current)}</strong></div>
        {preview && <div><span>Preview</span><strong>{summary(preview)}</strong></div>}
        {preview?.enabled && <p>Business demand can scale Pods. Separately authorized ESS purchases require sustained application CPU above target at the replica limit and node CPU ≥75% or memory ≥80%.</p>}
        {saved && !busy && !dirty && <p role="status">Autoscaling policy deployed.</p>}
        {error && <p role="alert">{error}</p>}
      </div>
    </fieldset>
    <DialogFooter>
      <Button type="button" variant="outline" disabled={busy} onClick={close}>{saved && !dirty?'Done':'Cancel'}</Button>
      <Button type="submit" disabled={busy || (!!saved && !dirty)}>{busy ? 'Checking…' : preview ? 'Save and redeploy' : 'Preview changes'}</Button>
    </DialogFooter>
  </form>
}

function ReplicaInput({label,name,initial,changed}:{label:string;name:string;initial:number;changed:()=>void}) {
  const [value,setValue]=useState(String(initial))
  function step(by:number) {
    setValue(String(Math.max(1,Math.min(8,Number(value)+by))))
    changed()
  }
  return <div className="cc-field">
    <label htmlFor={name}>{label}</label>
    <div className="cc-stepper">
      <button type="button" aria-label={'Decrease '+label} disabled={Number(value)<=1} onClick={()=>step(-1)}><Minus/></button>
      <Input id={name} required name={name} type="number" min={1} max={8} value={value} onChange={e=>setValue(e.target.value)}/>
      <button type="button" aria-label={'Increase '+label} disabled={Number(value)>=8} onClick={()=>step(1)}><Plus/></button>
    </div>
  </div>
}

function CpuInput({initial}:{initial:number}) {
  const [value,setValue]=useState(String(initial))
  const percent=Math.min(90,Math.max(30,Number(value)))
  return <div className="cc-cpu">
    <label htmlFor="cc-cpu">CPU target (%)</label>
    <Input id="cc-cpu" name="cpuPercent" type="number" min={30} max={90} required value={value} onChange={e=>setValue(e.target.value)}/>
    <input aria-label="CPU target slider" type="range" min={30} max={90} value={percent} onChange={e=>setValue(e.target.value)}
      style={{background:'linear-gradient(to right,var(--primary) '+(percent-30)/.6+'%,var(--input) 0)'}}/>
    <div><span>30%</span><span>90%</span></div>
  </div>
}
