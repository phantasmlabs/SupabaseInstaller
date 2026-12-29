import { useId, useRef, useState } from 'react'
import { Button } from '@/components/ui/button'
import { PlanSummary, steps, type Step } from './PlanSummary'
import { useQuery } from '@tanstack/react-query'
import { apiFetch } from '@/api/client'
import { AsyncState } from '@/components/app/AsyncState'
import { Badge } from '@/components/ui/badge'
import { Checkbox } from '@/components/ui/checkbox'
import { Input } from '@/components/ui/input'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs'
import { budgetLabels, seats, serviceLabels, type History, type Inventory, type Member, type Plan, type Service } from './types'

const grid = 'grid gap-4 sm:grid-cols-2'
const help = 'text-[13px] leading-5 text-muted-foreground'

function Choice({ label, value, options, onChange, disabled }: {
  label: string; value: string; options: [string, string][]; onChange: (value: string) => void; disabled?: boolean
}) {
  const id = useId()
  return <div className="min-w-0 space-y-1.5">
    <label htmlFor={id} className="text-[13px] font-medium">{label}</label>
    <Select value={value} disabled={disabled} onValueChange={next => { if (next !== null) onChange(next) }}>
      <SelectTrigger id={id} aria-label={label} className="w-full min-w-0">
        <SelectValue className="truncate">{options.find(([v]) => v === value)?.[1] ?? 'Select again'}</SelectValue>
      </SelectTrigger>
      <SelectContent>{options.map(([v, name]) => <SelectItem key={v} value={v}>{name}</SelectItem>)}</SelectContent>
    </Select>
  </div>
}

function Count({ label, value, onChange, min = 0, max = 100000, prefix = '' }: {
  label: string; value: number; onChange: (v: number) => void; min?: number; max?: number; prefix?: string
}) {
  const invalid = !Number.isInteger(value) || value < min || value > max
  return <label className="grid min-w-0 gap-1.5 text-[13px] font-medium">
    <span>{label}</span>
    <Input type="number" aria-label={prefix + label} value={Number.isFinite(value) ? value : ''} min={min} max={max} step={1}
      className="px-2 tabular-nums" aria-invalid={invalid} onChange={event => onChange(event.target.valueAsNumber)} />
    {invalid && <span className="text-xs text-destructive">{min}–{max}, whole numbers</span>}
  </label>
}

function Check({ label, value, onChange, prefix = '' }: { label: string; value: boolean; onChange: (v: boolean) => void; prefix?: string }) {
  const id = useId()
  return <div className="flex items-start gap-2">
    <Checkbox id={id} className="mt-0.5" checked={value} onCheckedChange={onChange} />
    <label htmlFor={id} className="cursor-pointer text-[13px] font-medium"><span className="sr-only">{prefix}</span>{label}</label>
  </div>
}

type Fields = { inventory: Inventory; plan: Plan; change: (patch: Partial<Plan>) => void }

export function PlanFields(props: Fields) {
  const [step, setStep] = useState<Step>('Nodes')
  const list = useRef<HTMLDivElement>(null)
  const index = steps.indexOf(step)
  const go = (next: Step) => {
    setStep(next)
    const tab = list.current?.querySelectorAll<HTMLButtonElement>('[role="tab"]')[steps.indexOf(next)]
    tab?.focus({ preventScroll: true })
    tab?.scrollIntoView?.({ block: 'nearest' })
  }
  return <Tabs value={step} onValueChange={value => setStep(value as Step)} className="min-w-0 gap-5">
    <TabsList ref={list} aria-label="Cluster plan" className="w-full max-[560px]:grid max-[560px]:grid-cols-3 max-[560px]:!h-auto">
      {steps.map(name => <TabsTrigger value={name} key={name} className="h-8 text-[13px]">{name}</TabsTrigger>)}
    </TabsList>
    <TabsContent value="Nodes"><Members {...props} /></TabsContent>
    <TabsContent value="Routing"><Routing {...props} /></TabsContent>
    <TabsContent value="Recovery"><Protection {...props} /></TabsContent>
    <TabsContent value="Capacity"><Capacity {...props} /></TabsContent>
    <TabsContent value="Summary"><PlanSummary {...props} go={go} /></TabsContent>
    <div className="flex flex-wrap items-center justify-between gap-2 border-t pt-4">
      <span className={help} aria-live="polite">Step {index + 1} of {steps.length}</span>
      <div className="flex flex-wrap gap-2">
        {index > 0 && <Button size="sm" variant="outline" onClick={() => go(steps[index - 1])}>Back</Button>}
        {index < steps.length - 1 && <Button size="sm" variant="secondary" onClick={() => go(steps[index + 1])}>
          Next · {steps[index + 1]}
        </Button>}
      </div>
    </div>
  </Tabs>
}

function Members({ inventory, plan, change }: Fields) {
  function edit(index: number, patch: Partial<Member>) {
    change({ members: plan.members.map((m, i) => i === index ? { ...m, ...patch } : m) })
  }
  const active = inventory.nodes.filter(n => n.state === 'active')
  return <section className="space-y-4">
    <div>
      <h2 className="font-heading font-semibold">One primary, two standbys</h2>
      <p className={help}>Choose three enrolled Agents in different failure domains. Each node stores a full database copy and has one vote.</p>
    </div>
    {!active.length && <p className="rounded-md border border-dashed p-3 text-sm">No active nodes yet. Enroll three Agents and enable project runtime on each host.</p>}
    {plan.members.map((m, index) => {
      const node = active.find(n => n.id === m.nodeId && n.generation === m.generation)
      const seat = 'Seat ' + seats[index]
      return <div key={index} className="grid min-w-0 items-end gap-3 rounded-lg border p-3 md:grid-cols-[minmax(0,1fr)_auto]">
        <Choice label={seat} value={node ? node.id : m.nodeId ? 'stale:' : ''} disabled={!m.nodeId && !active.length}
          options={[[ '', 'Choose a node' ], ...active.map(n => [n.id, n.id + ' · ' + n.failureDomain] as [string, string])]}
          onChange={id => edit(index, { nodeId: id, generation: active.find(n => n.id === id)?.generation ?? 0 })} />
        <div className="flex flex-wrap gap-x-4 gap-y-2 md:pb-1.5">
          {(['http', 'sql', 'writer'] as const).map(role =>
            <Check key={role} prefix={seat + ' '} label={role === 'writer' ? 'Writer' : role.toUpperCase()} value={m[role]} onChange={value => edit(index, { [role]: value })} />)}
        </div>
        {m.nodeId && !node && <p role="alert" className="text-xs text-destructive md:col-span-2">The node or credential generation changed. Choose a node again.</p>}
      </div>
    })}
    <p className={help}>Roles place HTTP/WebSocket, pooled SQL and primary-only writer endpoints. Each role needs at least two independent hosts.</p>
    <div>
      <h3 className="font-medium">Agent inventory</h3>
      <ul className="divide-y">
        {inventory.nodes.map(n => <li key={n.id} className="space-y-1 py-3">
          <div className="flex flex-wrap items-center gap-2">
            <strong className="font-medium">{n.id}</strong>
            <Badge variant="outline">{n.failureDomain}</Badge>
            <Badge variant="secondary">{n.state === 'active' ? (n.online ? 'Online' : 'Offline') : n.state}</Badge>
          </div>
          <p className={help}>Generation {n.generation} · {n.capabilityVersion ? 'Capability set v' + n.capabilityVersion : 'Capabilities unknown'}
            {n.lastSeen && <> · Last seen {new Date(n.lastSeen).toLocaleString()}</>}</p>
          {n.capabilities.length > 0 && <p className="font-mono text-xs text-muted-foreground">{n.capabilities.join(' · ')}</p>}
        </li>)}
      </ul>
    </div>
  </section>
}

const writerOptions: [string, string][] = [['writer', 'Primary-only writer'], ['member', 'Fixed member']]

function Routing({ inventory, plan, change }: Fields) {
  const ingress = plan.ingress
  const edit = (patch: Partial<Plan['ingress']>) => change({ ingress: { ...ingress, ...patch } })
  return <section className="space-y-5">
    <div>
      <h2 className="font-heading font-semibold">Redundant endpoints</h2>
      <p className={help}>Use stable DNS names. The check tests host ports {inventory.minPort}–{inventory.maxPort} on selected nodes. DNS, certificate chains and live traffic require a separate drill.</p>
    </div>
    <div className={grid}>
      {([['httpHost', 'HTTP and WebSocket'], ['sqlHost', 'Pooled SQL'], ['writerHost', 'Primary-only writer']] as const).map(([key, name]) =>
        <label key={key} className="grid gap-1.5 text-[13px] font-medium">{name} DNS
          <Input autoComplete="off" maxLength={253} value={ingress[key]} placeholder="service.example.com" onChange={event => edit({ [key]: event.target.value })} />
        </label>)}
      <Choice label="HTTP TLS" value={ingress.tls} options={[['external', 'External load balancer'], ['managed', 'Managed on each ingress']]} onChange={tls => edit({ tls })} />
      {([['httpPort', 'HTTP port'], ['sessionPort', 'Session port'], ['transactionPort', 'Transaction port'], ['writerPort', 'Writer port']] as const).map(([key, label]) =>
        <Count key={key} label={label} min={1} max={65535} value={ingress[key]} onChange={n => edit({ [key]: n })} />)}
    </div>
    <div className="space-y-3 border-t pt-4">
      <h3 className="font-medium">Database write paths</h3>
      <div className={grid}>
        {([['applications', 'Application backends'], ['management', 'Management SQL'], ['session', 'Session pool'], ['transaction', 'Transaction pool'], ['direct', 'Direct SQL']] as const).map(([key, label]) =>
          <Choice key={key} label={label} value={ingress[key]} options={key === 'direct' ? [['disabled', 'Disabled'], ...writerOptions] : writerOptions} onChange={value => edit({ [key]: value })} />)}
      </div>
      <p className={help}>Application traffic through Supavisor follows its backend route. Include direct clients in Capacity if direct SQL is enabled.</p>
    </div>
  </section>
}

function Protection({ plan, inventory, change }: Fields) {
  const source = inventory.sources.find(s => s.id === plan.sourceProjectId)
  const history = useQuery({
    queryKey: ['ha-preflight', 'source', source?.id],
    queryFn: ({ signal }) => apiFetch<History>('/api/projects/' + encodeURIComponent(plan.sourceProjectId) + '/backups', { signal }),
    enabled: Boolean(source), retry: false, refetchOnWindowFocus: false,
  })
  const points = history.data?.jobs.filter(j => j.status === 'SUCCEEDED' && j.scope === 'local' && j.backup?.scope === 'local'
    && j.backup.projectId === source?.id && j.backup.backupId === j.operationId && j.backup.revision === source?.revision) ?? []
  return <section className="space-y-4">
    <div>
      <h2 className="font-heading font-semibold">Replication and data protection</h2>
      <p className={help}>Replication and recovery points protect against different failures. Neither establishes a recovery time or data loss guarantee.</p>
    </div>
    <Choice label="Replication policy" value={plan.replication} options={[['strict_sync', 'Strict synchronous'], ['async', 'Asynchronous']]} onChange={replication => change({ replication })} />
    <p className={help}>{plan.replication === 'strict_sync' ? 'Writes can pause when no eligible standby can acknowledge them.' : 'Recent acknowledged writes may be lost during failover.'}</p>
    <Check label="The workload requires zero acknowledged write loss" value={plan.requireZeroLoss} onChange={requireZeroLoss => change({ requireZeroLoss })} />
    <Check label="The workload can wait for an eligible standby" value={plan.allowWritePause} onChange={allowWritePause => change({ allowWritePause })} />
    <Choice label="Target object storage" value={plan.storage} options={[['shared', 'Shared object backend'], ['local', 'Node-local files']]} onChange={storage => change({ storage })} />
    <div className="space-y-3 border-t pt-4">
      <h3 className="font-medium">Migration source</h3>
      <p className={help}>Choose a local point for the current configuration from the latest 50 jobs. Database-only backups omit project assets.</p>
      <Choice label="Source project" value={plan.sourceProjectId} options={[['', 'No source selected'], ...inventory.sources.map(s => [s.id, s.slug] as [string, string])]}
        onChange={sourceProjectId => change({ sourceProjectId, recoveryPointId: '' })} />
      {source && <>
        {history.isLoading && <AsyncState variant="loading" />}
        {history.isError && <AsyncState variant="error" title="Recovery points unavailable" onRetry={() => void history.refetch()} />}
        {history.data && !history.isError && <>
          <Choice label="Local recovery point" disabled={!points.length} value={plan.recoveryPointId}
            options={[['', 'Choose a point'], ...points.map(j => [j.operationId, j.operationId + ' · ' + new Date(j.backup!.createdAt).toLocaleString()] as [string, string])]}
            onChange={recoveryPointId => change({ recoveryPointId })} />
          {!points.length && <p className={help}>No matching local points for revision {source.revision}.</p>}
          {!history.data.enabled && <p className={help}>The source or its backup repository is unavailable.</p>}
        </>}
      </>}
    </div>
  </section>
}

function Capacity({ plan, change, inventory }: Fields) {
  const budget = (keys: (keyof Plan['budget'])[]) => <div className={grid}>
    {keys.map(key => <Count key={key} label={budgetLabels[key]} value={plan.budget[key]}
      min={['externalClients', 'otherDirect', 'directClients', 'reconnect', 'operations'].includes(key) ? 0 : 1}
      onChange={n => change({ budget: { ...plan.budget, [key]: n } })} />)}
  </div>
  function edit(index: number, patch: Partial<Service>) {
    change({ services: plan.services.map((s, i) => i === index ? { ...s, ...patch } : s) })
  }
  return <section className="space-y-5">
    <div>
      <h2 className="font-heading font-semibold">Peak capacity per node</h2>
      <p className={help}>Set the free resources needed on each host for a full database copy, workload peaks and deployment overlap. Use measured requirements.</p>
    </div>
    {budget(['freeCores', 'freeMemoryGiB', 'freeDiskGiB'])}
    <div className="space-y-3 border-t pt-4">
      <h3 className="font-medium">PostgreSQL and Supavisor</h3>
      {budget(['maxConnections', 'poolerInternal', 'poolerClients', 'externalClients', 'realtime', 'otherDirect', 'directClients', 'reconnect', 'operations'])}
      <p className={help}>Include Meta, analytics and any other direct pools. Reserve at least 10 slots for operations and a separate allowance for reconnects.</p>
    </div>
    <div className="space-y-3 border-t pt-4">
      <h3 className="font-medium">Replica placement</h3>
      <p className={help}>New lab applications include PostgREST and Functions{inventory.appServices?.map(k => ', ' + serviceLabels[k])}.
        Additional services use direct writer connections and require both app runtimes on the same seat.</p>
      <p className={help}>A, B and C show the number of replicas on each node. Set the minimum serving replicas needed at peak and the maximum extra replicas during rollout. Pool is the per-replica connection limit.</p>
      {plan.services.map((s, i) => {
        const name = serviceLabels[s.name]
        return <div key={s.name} className="space-y-3 rounded-lg border p-3">
          <h4 className="font-medium">{name}</h4>
          <div className="grid grid-cols-3 gap-2 sm:grid-cols-6">
            {s.replicas.map((value, j) => <Count key={j} prefix={name + ' seat '} label={seats[j]} value={value} max={100} onChange={n => edit(i, { replicas: s.replicas.map((v, k) => k === j ? n : v) })} />)}
            <Count prefix={name + ' '} label="Min" min={1} max={300} value={s.minimumReady} onChange={minimumReady => edit(i, { minimumReady })} />
            <Count prefix={name + ' '} label="Extra" max={100} value={s.surge} onChange={surge => edit(i, { surge })} />
            {s.name !== 'gateway' && <Count prefix={name + ' '} label="Pool" min={1} value={s.pool} onChange={pool => edit(i, { pool })} />}
          </div>
          {s.name === 'supavisor' ? <p className={help}>Set the combined backend pool limit across roles and databases. The internal pool is added separately.</p>
            : s.name !== 'gateway' && <Choice label={name + ' connection path'} value={s.path} options={[['direct', 'Direct to writer'], ['pooler', 'Via Supavisor']]} onChange={path => edit(i, { path })} />}
        </div>
      })}
    </div>
  </section>
}
