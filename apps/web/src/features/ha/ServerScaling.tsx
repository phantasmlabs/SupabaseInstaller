import { DialogFooter } from '@/components/ui/dialog'
import { useQuery } from '@tanstack/react-query'
import { ChevronDown, Cloud, Info } from 'lucide-react'
import { useState, type FormEvent } from 'react'
import { apiFetch } from '@/api/client'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'

type Policy = {
  enabled:boolean; template:string; maxWorkers:number; budgetCents:number
  upWindows:number; downWindows:number; cooldown:number
}
type ESS = {
  policy:Policy; preview?:Policy & {approval:string; expires:number}
  region:string; workers:number; ceiling:number; monthlyCeiling:number; reserved:number
  configured:boolean; estimatedCents:number
  templates:{label:string;instanceType:string;hourlyCents:number;nextReservation:number}[]; pending:string
}
type Props = { projectId:string; refresh:()=>void; close:()=>void }
const price = (cents:number) => '¥'+(cents/100).toFixed(2)
const fields = ['enabled','template','maxWorkers','budgetCents','upWindows','downWindows','cooldown'] as const
const matches = (a:Policy,b:Policy) => fields.every(k=>a[k]===b[k])
const option = (ess:ESS,label:string) => ess.templates.find(t=>t.label===label)

export function ServerScaling({projectId,close,refresh}:Props) {
  async function request(command:object, signal?:AbortSignal) {
    const response = await apiFetch<{ess?:ESS;error?:string}>('/api/projects/'+encodeURIComponent(projectId)+'/servers',
      {method:'POST',body:JSON.stringify(command),signal})
    if(response.error || !response.ess?.policy || !response.ess.templates?.length)
      throw new Error(response.error || 'No ESS group is available for this project. Check the group binding and RAM access.')
    return response.ess
  }
  const status = useQuery({queryKey:['ess-status',projectId],retry:false,gcTime:0,refetchOnWindowFocus:false,
    queryFn:({signal})=>request({action:'essStatus'},signal)})
  const [review,setReview] = useState<ESS>()
  const [saved,setSaved] = useState<ESS>()
  const [busy,setBusy] = useState(false)
  const [error,setError] = useState('')
  const [dirty,setDirty] = useState(false)
  const current = saved ?? status.data
  if(!current) return <div className="cc-body">
    {status.isPending ? <p role="status">Checking Alibaba Cloud ESS…</p> : <>
      <div className="cc-hint" role="alert"><Cloud/><div><strong>Alibaba Cloud ESS unavailable</strong>
        <p>{status.error?.message}</p></div></div>
      <Button variant="outline" onClick={()=>status.refetch()}>Retry</Button>
    </>}
  </div>
  const policy = current.policy
  const draft = review?.preview
  const creating = current.configured===false
  const replacing = !!draft && draft.template!==policy.template
  const estimated = current.estimatedCents ?? 0
  function edit() {
    setReview(undefined)
    setDirty(true)
    setError('')
  }
  async function submit(event:FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if(!current || busy || current.pending) return
    const data = new FormData(event.currentTarget)
    const proposed:Policy = {
      enabled:data.has('enabled'),template:String(data.get('template')),maxWorkers:Number(data.get('maxWorkers')),
      budgetCents:Math.round(Number(data.get('budget'))*100),upWindows:Number(data.get('upWindows')),
      downWindows:Number(data.get('downWindows')),cooldown:Number(data.get('cooldown')),
    }
    setError('')
    setBusy(true)
    try {
      if(proposed.enabled && current.reserved>current.monthlyCeiling)
        throw new Error('Reserved capacity exceeds the monthly limit. Disable server scaling to continue.')
      const instance = option(current,proposed.template)
      if(proposed.enabled && !policy.enabled && instance && current.workers<proposed.maxWorkers) {
        const required = current.reserved + instance.nextReservation
        if(proposed.budgetCents<required)
          throw new Error('Existing reservations and one additional worker require '+price(required)+' this month.')
      }
      if(draft) {
        if(!matches(draft,proposed) || !(draft.expires*1000>Date.now()) || (draft.enabled && !data.has('accept')))
          throw new Error('Review this policy again before deployment.')
        const applied = await request({action:'essApply',approval:draft.approval})
        if(applied.configured===false || !matches(applied.policy,draft)) throw new Error('Deployment not confirmed. Reopen this panel to check the live policy.')
        setSaved(applied)
        setReview(undefined)
        setDirty(false)
        refresh()
      } else {
        const plan = await request({action:'essPlan',...proposed})
        const preview = plan.preview
        if(!preview?.approval || !matches(preview,proposed) || !(preview.expires*1000>Date.now()) ||
          !instance || option(plan,preview.template)?.hourlyCents!==instance.hourlyCents || plan.configured!==current.configured || plan.region!==current.region || !matches(plan.policy,policy))
          throw new Error('Policy or group changed. Reopen this panel for the latest settings.')
        setReview(plan)
      }
    } catch(e) {
      setReview(undefined)
      setError(e instanceof Error ? e.message : 'Check the live policy before retrying.')
    } finally { setBusy(false) }
  }
  return <form key={JSON.stringify([policy,current.configured])} onSubmit={submit} className="ess-form grid min-w-0 gap-5">
    <fieldset disabled={busy || !!current.pending} className="cc-body">
      <div className="ess-group">
        <Cloud/><strong>Alibaba Cloud ESS</strong>
        <span className="ess-state" data-on={policy.enabled}>{creating?'Not set up':policy.enabled?'Enabled':'Paused'}</span>
        <p>{current.region} · {current.workers}/{policy.maxWorkers} workers · Monthly budget
        </p>
        <dl className="ess-balance">
          <div><dt>Est. usage</dt><dd>{price(estimated)}</dd></div>
          <div><dt>Reserved</dt><dd>{price(Math.max(0,current.reserved-estimated))}</dd></div>
          <div><dt>Available</dt><dd>{price(Math.max(0,policy.budgetCents-current.reserved))}</dd></div>
        </dl>
      </div>
      {creating && <div className="cc-hint"><Info/><div><strong>Create a scaling group</strong>
        <p>Use the project network and worker key. The new group starts empty. Enable automatic purchases separately.</p></div></div>}
      <div hidden={!!draft} onChange={edit}>
        <ServerFields current={current}/>
      </div>
      {draft && review && <Review ess={review} draft={draft}/>}
      {current.pending ? <p role="status">Pending operation · {current.pending}</p> :
        saved && !dirty && <p className="text-primary" role="status">Server scaling policy deployed.</p>}
      {error && <p className="text-destructive" role="alert">{error}</p>}
    </fieldset>
    <DialogFooter>
      <Button type="button" disabled={busy} variant="outline" onClick={draft?edit:close}>{draft?'Back':saved && !dirty?'Done':'Cancel'}</Button>
      <Button type="submit" disabled={busy || !!current.pending || (!!saved && !dirty)}>
        {busy ? draft?'Deploying…':'Checking…' : !draft?'Preview changes': creating?'Create group':replacing?'Redeploy group':draft.enabled ? policy.enabled?'Redeploy policy':'Deploy policy' : 'Deploy paused'}
      </Button>
    </DialogFooter>
  </form>
}

function ServerFields({current}:{current:ESS}) {
  const p = current.policy
  const [template,setTemplate] = useState(p.template)
  const [enabled,setEnabled] = useState(p.enabled)
  const selected = option(current,template)
  const locked = p.enabled || current.workers>0 || !!current.pending
  const overLimit = current.reserved>current.monthlyCeiling
  return <div className="ess-fields">
    <div className="cc-toggle">
      <div><label htmlFor="ess-enabled">Automatic server scaling</label>
        <p>{enabled?'ESS can add and release paid workers.':'Existing servers stay in place when disabled.'}</p></div>
      <input disabled={current.configured===false || template!==p.template || (overLimit && !enabled)} id="ess-enabled" type="checkbox" name="enabled" checked={enabled} onChange={e=>setEnabled(e.target.checked)}/>
    </div>
    {overLimit && <div className="cc-hint ess-warning" role="status"><Info/><div>
      <strong>Monthly limit exceeded</strong>
      <p>The reservation ledger exceeds {price(current.monthlyCeiling)}. Reservations are not invoices. You can deploy a paused policy, but cannot enable purchases.</p>
    </div></div>}
    <div className="cc-field">
      <div className="ess-label"><label htmlFor="ess-template">Worker template</label>
        {selected && <span>Up to {price(selected.hourlyCents)}/h each</span>}</div>
      {(locked || current.templates.length===1) && selected ? <>
        <input type="hidden" name="template" value={template}/>
        <Input id="ess-template" readOnly value={selected.instanceType}/>
      </> : <select id="ess-template" name="template" required value={template} onChange={e=>setTemplate(e.target.value)}>
        {!selected && <option value="">Select a template</option>}
        {current.templates.map(t=><option key={t.label} value={t.label}>{t.instanceType} · {price(t.hourlyCents)}/h</option>)}
      </select>}
      {locked && <span className="text-muted-foreground">Changing instance type requires a paused, empty group.</span>}
      {!locked && template!==p.template && <span className="text-muted-foreground">Redeploy the empty group first. Scaling will stay paused.</span>}
    </div>
    <div className="cc-limits">
      <label className="cc-field">Max workers<Input name="maxWorkers" type="number" min={1} max={Math.min(99,current.ceiling)} defaultValue={p.maxWorkers} required/></label>
      <label className="cc-field">Monthly budget (¥)<Input name="budget" type="number" min={enabled && selected?selected.nextReservation/100:0} max={current.monthlyCeiling/100}
        step="0.01" defaultValue={(p.budgetCents/100).toFixed(2)} required/></label>
    </div>
    {enabled && selected && <p className="ess-min">One worker requires a {price(selected.nextReservation)} reservation through the end of this UTC month.</p>}
    <details onInvalidCapture={e=>{e.currentTarget.open=true}}>
      <summary>Scaling rules<ChevronDown/></summary>
      <p>Set consecutive high and low load samples and the wait between changes. Proactive scale-in requires at least 10 minutes of continuous low load.</p>
      <div className="ess-rules">
        <label className="cc-field">Scale out<Input type="number" name="upWindows" min={1} max={60} defaultValue={p.upWindows} required/></label>
        <label className="cc-field">Scale in<Input type="number" name="downWindows" min={1} max={120} defaultValue={p.downWindows} required/></label>
        <label className="cc-field">Cooldown (s)<Input type="number" name="cooldown" min={0} max={3600} defaultValue={p.cooldown} required/></label>
      </div>
    </details>
  </div>
}

function Review({ess,draft}:{ess:ESS;draft:Policy}) {
  const instance = option(ess,draft.template)!
  return <>
    <div className="cc-policy ess-review">
      <div><span>Worker template</span><strong>{instance.instanceType}</strong></div>
      {draft.template!==ess.policy.template && <div><span>Replaces</span><strong>{option(ess,ess.policy.template)?.instanceType}</strong></div>}
      <div><span>Worker limit</span><strong>{draft.maxWorkers} × {price(instance.hourlyCents)}/h</strong></div>
      <div><span>Monthly budget</span><strong>{price(draft.budgetCents)}</strong></div>
      <div><span>Scale out / in</span><strong>{draft.upWindows} / {draft.downWindows} samples</strong></div>
      <div><span>Cooldown</span><strong>{draft.cooldown}s</strong></div>
    </div>
    {draft.enabled && <p>Purchases require the replica limit and high application CPU for {draft.upWindows} samples, plus node CPU ≥75% or memory ≥80%. Request volume alone cannot trigger a purchase.</p>}
    {draft.enabled ? <label className="cc-confirm"><input type="checkbox" name="accept" required/>
      I authorize automatic purchases and releases of ESS workers. At full capacity the estimated rate is {price(instance.hourlyCents*draft.maxWorkers)}/hour.</label> :
      <div className="cc-hint"><Info/>{ess.configured===false || draft.template!==ess.policy.template?'The group will stay empty and paused. No servers will be purchased.':'Server scaling will be paused. Existing workers continue to incur charges until released.'}</div>}
  </>
}
