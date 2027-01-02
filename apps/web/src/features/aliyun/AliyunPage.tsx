import { ConfirmAction } from '@/components/app/ConfirmAction'
import { useQuery, useMutation, useQueryClient } from '@tanstack/react-query'
import { useState, type ReactNode } from 'react'
import { Link, Navigate, useSearchParams } from 'react-router-dom'
import { ArrowLeft, RefreshCw, ShieldCheck } from 'lucide-react'
import { apiFetch } from '@/api/client'
import { sessionQueryOptions } from '@/api/session'
import { PageHeader } from '@/components/app/PageHeader'
import { Card, CardHeader, CardContent, CardTitle, CardDescription } from '@/components/ui/card'
import { Button, buttonVariants } from '@/components/ui/button'
import { Input } from '@/components/ui/input'

const selectClass = 'h-[34px] rounded-md border border-input bg-background px-2'
const money = (cents: number) => '¥' + (cents / 100).toFixed(2)
const modes = {
  single: 'Single Server',
  ha: 'Elastic HA · 3 database + 1 app',
  elastic: 'Elastic HA · 3 database + 1 app + 1 reader',
}

function Field({ name, children }: { name: string; children: ReactNode }) {
  return <label className="grid min-w-0 gap-1.5 font-medium">{name}{children}</label>
}

export function AliyunPage() {
  const session = useQuery({ ...sessionQueryOptions(), enabled: false }).data
  if (!session?.aliyun) return <Navigate to="/projects" replace />
  return <main className="page space-y-5" data-density="dashboard">
    <PageHeader title="Alibaba Cloud" description="Connect an existing ECS instance and review deployments."
      actions={<Link className={buttonVariants({ variant: 'outline' })} to="/projects"><ArrowLeft /> Projects</Link>} />
    {session.mustChangePassword
      ? <p role="alert"><Link className="underline" to="/settings">Change your password</Link> to manage deployments.</p>
      : <CloudConsole />}
  </main>
}

type Host = { status?:string; id: string; name: string; zone: string; ip: string }
type Deployment = {
  name: string; region: string; zone: string; mode: keyof typeof modes; origin: string; existing?: string
  instanceType: string; diskGiB: number; maxWorkers: number; budgetCents: number
  fixedCents: number; peakCents: number; hourlyCents: number; nodes: string[]; approval: string
  expires: number; stage: 'planned' | 'base' | 'workers' | 'installed'
  health?: {
    checkedAt: number; nodes: number; readyNodes: number
    services: { name: string; ready: number; desired: number }[]
    workers: number; maxWorkers: number; groupState: string; issues: string[]
  }
}
export type CloudState = {
  singleOnly?: boolean; inventoryOnly?: boolean; planOnly?: boolean; connected: boolean; accountId?: string; region?: string; busy: boolean
  action?: string; target?: string; error?: string; hosts?: Host[]; inventory?: Host[]; inventoryAt?:number; inventoryError?:boolean; projects: Deployment[]
}
const actions = {
  connect: 'Checking RAM identity and loading ECS inventory',
  disconnect: 'Disconnecting account',
  plan: 'Checking network, capacity and pricing',
  apply: 'Deploying resources',
  inspect: 'Checking health',
  restart: 'Restarting REST',
}
type Command = { action: keyof typeof actions; name?: string; region?: string; approval?: string }
type Dispatch = (command: Command) => void
const problems: Record<string, string> = {
  nodes: 'Node count or readiness differs from the expected topology.',
  ess: 'Worker capacity or configuration differs from the approved scaling group.',
  database: 'No healthy database or connection pool sample.',
  watch: 'The HA watcher is offline.',
  'db-prom': 'Database monitoring is unavailable.',
}
const endpoint = '/api/host/aliyun'
const queryKey = ['host-aliyun']

function CloudConsole() {
  const client = useQueryClient()
  const [params] = useSearchParams()
  const existing = params.get('existing') || ''
  const state = useQuery({
    queryKey, retry: false, gcTime: 0,
    queryFn: ({ signal }) => apiFetch<CloudState>(endpoint, { signal }),
    refetchInterval: q => q.state.data?.busy ? 2500 : 30000,
  })
  const change = useMutation({
    mutationFn: (command: Command) => apiFetch<CloudState>(endpoint, { method: 'POST', body: JSON.stringify(command) }),
    retry: false,
    onMutate: () => client.cancelQueries({ queryKey }),
    onSuccess: data => client.setQueryData(queryKey, data),
    onError: () => client.invalidateQueries({ queryKey }),
  })
  const data = state.data
  const busy = !!data?.busy || change.isPending
  const action = (change.isPending ? change.variables.action : data?.action) as keyof typeof actions
  const target = change.isPending ? change.variables.name : data?.target
  const send: Dispatch = command => { if (!busy && !state.isError) change.mutate(command) }
  const [draft, setDraft] = useState<Deployment | 'new'>('new')
  const editing = draft !== 'new' && data?.projects?.find(p => p.approval === draft.approval && p.stage === 'planned')
  return <>
    <div aria-live="polite">
      {busy && <p role="status" className="flex items-center gap-2 rounded-md border bg-muted p-3 text-sm">
        <RefreshCw className="size-4 animate-spin" />{actions[action] || 'Working'}{target && ' · ' + target}…
      </p>}
      {state.isLoading && <p>Loading cloud account…</p>}
      {state.isError && <p role="alert">Unable to refresh cloud state. <Button onClick={() => state.refetch()}>Retry</Button></p>}
      {change.isError && <p role="alert">Request not confirmed. {change.error.message} Check the latest status before retrying.</p>}
      {!busy && !state.isError && !change.isError && !data?.error && data?.target && data.action &&
        <p role="status" className="text-sm text-primary">{data.target} · {{
          plan:'Plan ready for review', apply:'Deployment completed', restart:'REST restarted', inspect:'Health check completed',
        }[data.action]}</p>}
      {!busy && data?.error && <p role="alert" className="break-words rounded-md border border-destructive p-3">{data.error}</p>}
    </div>
    {data && <fieldset className="min-w-0 space-y-5 disabled:opacity-70" disabled={busy || state.isError}>
      <Card>
        <CardHeader>
          <CardTitle className="flex items-center gap-2"><ShieldCheck className="size-4 text-primary" />RAM connection</CardTitle>
          <CardDescription>{data.connected ? 'Account ' + data.accountId + ' · ' + data.region :
            'Use the RAM identity configured on the Installer host. Credentials stay on the server.'}</CardDescription>
        </CardHeader>
        <CardContent>
          <form key={data.region} className="flex flex-wrap items-end gap-3" onSubmit={event => {
            event.preventDefault()
            send({ action: 'connect', region: String(new FormData(event.currentTarget).get('region')).trim() })
            setDraft('new')
          }}>
            <Field name="Region"><Input name="region" readOnly={data.inventoryOnly} required pattern="[a-z0-9\-]+" defaultValue={data.region || 'cn-hangzhou'} list="regions" /></Field>
            <datalist id="regions">{['cn-hangzhou','cn-wulanchabu','cn-shanghai','cn-beijing','cn-shenzhen','ap-southeast-1'].map(r => <option key={r} value={r} />)}</datalist>
            <Button type="submit" variant={data.connected ? 'outline' : 'default'}>{data.connected ? 'Refresh connection' : 'Connect RAM'}</Button>
            {data.connected && <ConfirmAction key={JSON.stringify([data.accountId, data.region])}
              label="Disconnect" variant="ghost" title="Disconnect this account?"
              description={`Existing resources will continue running and billing. Account ${data.accountId ?? ''} · ${data.region}`}
              confirm="Disconnect account" disabled={busy || state.isError}
              onConfirm={() => { setDraft('new'); send({ action: 'disconnect' }) }} />}
          </form>
        </CardContent>
      </Card>
      {(data.inventoryOnly || data.connected) && <Card>
        <CardHeader><CardTitle>ECS instances</CardTitle>
          <CardDescription>Regional inventory · {data.region}. Cloud instances may be outside this cluster.</CardDescription>
        </CardHeader>
        {data.inventoryError && <p role="alert">Cloud refresh failed. Showing the last available inventory.</p>}
        <CardContent>{data.connected ? (data.inventory ?? data.hosts)?.length ? (data.inventory ?? data.hosts)?.map(host =>
          <div key={host.id} className="grid gap-2 border-b py-3 text-sm sm:grid-cols-4">
            <strong>{host.name} {host.status}</strong><span>{host.id}</span><span>{host.zone}</span><span>{host.ip}</span>
          </div>) : 'No instances reported in this region.' : 'Connect RAM to view this region.'}</CardContent>
      </Card>}
      {data.planOnly && <p role="status">Preview only. You can review costs and plans. Deployment and REST restarts are disabled.</p>}
      {!data.inventoryOnly && data.connected && data.region && <>
        {data.projects?.map(project => <ProjectCard key={JSON.stringify([data.accountId, data.region, project.name, project.approval, project.stage])} busy={busy || state.isError} project={project} send={send} planOnly={data.planOnly || data.singleOnly}
          edit={!data.singleOnly && reusable(project) && project.region === data.region ? () => { setDraft(project); document.getElementById('cloud-plan')?.scrollIntoView?.() } : undefined} />)}
        {data.singleOnly || !data.hosts?.length ? <Card>
          <CardHeader><CardTitle>Existing servers</CardTitle>
            <CardDescription>Deploy a project via SSH on an existing server, or open a project’s overview to join a worker.</CardDescription>
          </CardHeader>
          <CardContent><Link to="/ha/nodes" className="underline">View servers</Link></CardContent>
        </Card> : <PlanForm key={[data.accountId,data.region,editing ? editing.approval : 'new'].join('/')}
          existing={existing} region={data.region} hosts={data.hosts} draft={editing || undefined}
          reset={() => setDraft('new')} send={send} />}
      </>}
    </fieldset>}
  </>
}

function reusable(plan: Deployment) {
  return !!plan.existing && plan.mode === 'single' && plan.nodes?.length === 0 && plan.maxWorkers === 0 && plan.peakCents === 0
}

function PlanForm({ region, hosts, draft, reset, send, existing }: {
  existing: string
  region: string; hosts: Host[]; draft?: Deployment; reset: () => void; send: Dispatch
}) {
  const selection = draft?.existing ?? existing
  return <Card id="cloud-plan">
    <CardHeader>
      <CardTitle>{draft ? 'Revise plan' : 'Use existing ECS'}</CardTitle>
      <CardDescription>Deploy a Single Server project on a clean Ubuntu host in {region}. To expand an existing cluster, use Add Server in its overview.</CardDescription>
    </CardHeader>
    <CardContent>
      <form className="space-y-4" onSubmit={event => {
        event.preventDefault()
        const values = new FormData(event.currentTarget)
        const field = (key: string) => String(values.get(key) ?? '').trim()
        if (!hosts.some(h => h.id === field('existing'))) return
        const command = {
          action: 'plan' as const, name: field('name'), region, origin: field('origin'), mode: 'single',
          existing: field('existing'), maxWorkers: 0, budgetCents: 0,
          // The legacy plan schema requires both fields even when no instance is created.
          instanceType: draft?.instanceType ?? 'ecs.u1-c1m2.large', diskGiB: draft?.diskGiB ?? 100,
        }
        send(command)
      }}>
        <Field name="Existing server">
          <select className={selectClass} required name="existing" defaultValue={hosts.some(h => h.id === selection) ? selection : ''}>
            <option value="">Select a running Linux server</option>
            {hosts.map(h => <option key={h.id} value={h.id}>{h.name} · {h.id} · {h.zone} · {h.ip}</option>)}
          </select>
        </Field>
        <div className="grid gap-4 sm:grid-cols-2">
          <Field name="Project name"><Input required name="name" readOnly={!!draft} defaultValue={draft?.name} pattern="[a-z][a-z0-9\-]{0,18}[a-z0-9]" placeholder="shop" /></Field>
          <Field name="HTTPS origin"><Input required type="url" name="origin" defaultValue={draft?.origin} placeholder="https://shop.example.com" pattern="https://[A-Za-z0-9.\-]+" /></Field>
        </div>
        <div className="flex flex-wrap justify-end gap-3">
          {draft && <Button variant="outline" type="button" onClick={reset}>Cancel revision</Button>}
          <Button type="submit">Preview plan</Button>
        </div>
      </form>
    </CardContent>
  </Card>
}

function ProjectCard({ project: p, send, edit, planOnly, busy }: { busy: boolean; planOnly?: boolean; project: Deployment; send: Dispatch; edit?: () => void }) {
  const [approved, setApproved] = useState(false)
  const installed = p.stage === 'installed'
  const planned = p.stage === 'planned'
  const over = p.peakCents > p.budgetCents
  const expired = planned && p.expires * 1000 <= Date.now()
  const health = p.health
  return <Card>
    <CardHeader>
      <CardTitle className="flex flex-wrap items-center justify-between gap-2">
        {p.name}
        <span className="rounded-md border px-2 py-1 text-xs font-medium">{{
          planned:'Plan ready', base:'Base stack started', workers:'Worker stack started', installed:'Installed',
        }[p.stage]}</span>
      </CardTitle>
      <CardDescription>{p.origin} · {p.zone} · {modes[p.mode]}</CardDescription>
    </CardHeader>
    <CardContent className="space-y-4">
      <dl className="grid grid-cols-2 gap-4 rounded-md border bg-muted/30 p-4 sm:grid-cols-4">
        {[
          ['New fixed ECS', p.nodes?.length || 0], ['Worker limit', p.maxWorkers],
          ['Fixed ECS / h', money(p.fixedCents)], ['Peak ECS / h', money(p.peakCents)],
        ].map(([label,value]) => <div key={label}><dt className="text-muted-foreground">{label}</dt><dd className="mt-1 text-lg tabular-nums">{value}</dd></div>)}
      </dl>
      {p.existing && <p>Retain {p.existing}, its disks and login. {Boolean(p.nodes?.length || p.maxWorkers) && 'Add the project security group for private communication.'}</p>}
      {Boolean(p.nodes?.length || p.maxWorkers) && <p>New instances · {p.instanceType} · {p.diskGiB} GiB PL1 · {money(p.hourlyCents)}/hour each</p>}
      {!installed && (!reusable(p) || planOnly) ? <p>Read-only deployment record. No servers will be purchased.</p> : !installed ? <>
        <p>Provision private OSS storage and RAM access. {p.maxWorkers > 0 && 'Bind a controller role and create an empty ESS group. Automatic purchases stay disabled.'}</p>
        <p>Hourly limit {money(p.budgetCents)} for new ECS only. Storage, network and existing resources may incur additional charges. DNS and HTTPS require separate setup.</p>
        {planned && <p>Plan expires {new Date(p.expires * 1000).toLocaleString()}.</p>}
        {over && <p role="alert">Peak hourly cost exceeds the limit. Revise the plan.</p>}
        {expired && <p role="alert">Plan expired. Preview again before deploying.</p>}
        {!planOnly && !expired && !over && <label className="flex items-start gap-2">
          <input className="mt-0.5" type="checkbox" checked={approved} onChange={e => setApproved(e.target.checked)} />
          I approve deployment on {p.existing} and the listed storage and network charges.
        </label>}
        <div className="flex flex-wrap gap-2">
          {planned && edit && <Button type="button" variant="outline" onClick={edit}>Revise plan</Button>}
          <Button type="button" disabled={planOnly || !approved || expired || over || !p.approval}
            onClick={() => {
              setApproved(false)
              if (!planned || p.expires * 1000 > Date.now()) send({action:'apply',name:p.name,approval:p.approval})
            }}>{planned ? 'Deploy' : 'Resume deployment'}</Button>
        </div>
      </> : <>
        {health && <div className="space-y-2">
          <p>Checked {new Date(health.checkedAt * 1000).toLocaleString()} · {health.readyNodes}/{health.nodes} nodes ready · {health.workers}/{health.maxWorkers} workers {health.groupState}</p>
          <div className="flex flex-wrap gap-2">{health.services?.map(item =>
            <span className={'rounded-md border px-2 py-1 ' + (item.ready < item.desired ? 'border-destructive' : '')} key={item.name}>{item.name} · {item.ready}/{item.desired}</span>)}</div>
          {health.issues?.map(issue => <p key={issue} role="alert">{problems[issue] ?? (issue + " replicas are not ready.")}</p>)}
        </div>}
        <div className="flex flex-wrap gap-2">
          <Button type="button" variant="outline" onClick={() => send({ action:'inspect',name:p.name })}><RefreshCw /> Check health</Button>
          <ConfirmAction label="Restart REST" title={`Restart REST for ${p.name}?`}
            description="Requests may be briefly interrupted. The database will stay online."
            confirm="Confirm REST restart" disabled={busy || !!planOnly || !p.approval}
            onConfirm={() => send({action:'restart', name:p.name, approval:p.approval})} />
        </div>
      </>}
    </CardContent>
  </Card>
}
