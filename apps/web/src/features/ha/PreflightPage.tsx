import { Link, useLocation } from 'react-router-dom'
import { useMutation, useQuery } from '@tanstack/react-query'
import { CalendarClock, ClipboardCheck, LockKeyhole, RefreshCw } from 'lucide-react'
import { useState } from 'react'
import { HANavigation } from './HANavigation'
import { apiFetch } from '@/api/client'
import { useHAPreflight } from '@/api/session'
import { NotFoundPage } from '@/app/router'
import { AsyncState } from '@/components/app/AsyncState'
import { PageHeader } from '@/components/app/PageHeader'
import { Alert, AlertDescription, AlertTitle } from '@/components/ui/alert'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Spinner } from '@/components/ui/spinner'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { PlanFields } from './PlanFields'
import { ReconnectBudget } from './ReconnectBudget'
import { ReserveAction, ReservationsPanel } from './Reservations'
import { checkPreview, useReservations, type Reservations } from './useReservations'
import { seats, serviceLabels, type SeatCapacity, type HAReservation, type Inventory, type Plan, type Report } from './types'

const path = '/api/ha/preflight'

export function PreflightPage() {
  const enabled = useHAPreflight()
  const reservations = useReservations(enabled)
  const [loaded, setLoaded] = useState<{ item: HAReservation; version: number }>()
  function load(item: HAReservation) {
    setLoaded(old => ({ item, version: (old?.version ?? 0) + 1 }))
    reservations.setOpen(false)
  }
  const inventory = useQuery({
    queryKey: ['ha-preflight', 'inventory'],
    queryFn: ({ signal }) => apiFetch<Inventory>(path, { signal }),
    enabled, retry: false, gcTime: 0, refetchOnWindowFocus: false, refetchOnReconnect: false,
  })
  if (!enabled) return <NotFoundPage />
  return <main className="page min-w-0 space-y-5 [overflow-wrap:anywhere]" data-density="dashboard">
    <HANavigation />
    <PageHeader eyebrow="Planning preview" title="Cluster preflight"
      description="Check a three-node HA plan against current Agents, recovery evidence and connection limits. Preflight is read-only."
      actions={<Button variant="outline" aria-expanded={reservations.open} aria-controls="ha-reservations"
        onClick={() => reservations.setOpen(!reservations.open)}>
        <CalendarClock />{reservations.open ? 'Hide reservations' : 'View reservations'}
      </Button>} />
    {reservations.open && <ReservationsPanel reservations={reservations}
      load={inventory.data && !inventory.isError ? load : undefined} />}
    {inventory.isLoading && <AsyncState variant="loading" />}
    {inventory.isError && <AsyncState variant="error" title="Cluster inventory unavailable" description={inventory.error.message} onRetry={() => void inventory.refetch()} />}
    {inventory.data && <Planner key={loaded?.version ?? 0} loaded={loaded?.item} reservations={reservations}
      inventory={inventory.data} refreshing={inventory.isFetching} unavailable={inventory.isError}
      refresh={() => void inventory.refetch()} />}
  </main>
}

function Planner({ inventory, refreshing, unavailable, refresh, loaded, reservations }: {
  loaded?: HAReservation; reservations: Reservations
  inventory: Inventory; refreshing: boolean; unavailable: boolean; refresh: () => void
}) {
  const recovery = useLocation().state?.recovery
  const source = typeof recovery?.id === "string" && inventory.sources.find(s => s.id === recovery?.id && s.revision === recovery?.revision)
  const eligible = source && typeof recovery?.point === 'string' && /^[A-Za-z0-9_-]{1,128}$/.test(recovery.point)
  const changedSource = !loaded && !!recovery && !eligible
  const [plan, setPlan] = useState<Plan>(() => loaded?.plan ?? (eligible ? {
    ...inventory.example, sourceProjectId: source.id, recoveryPointId: recovery.point,
  } : inventory.example))
  const check = useMutation({
    mutationFn: async (draft: Plan) => {
      const report = await apiFetch<Report>(path, { method: 'POST', body: JSON.stringify(draft) })
      checkSeatCapacity(draft, report.capacityBySeat)
      return checkPreview(report)
    },
    networkMode: 'always', retry: false,
  })
  const matched = plan.members.filter(m => m.nodeId && inventory.nodes.some(n => n.state === 'active' && n.id === m.nodeId && n.generation === m.generation))
  const stale = matched.length !== plan.members.filter(m => m.nodeId).length
  const invalid = [...Object.values(plan.budget), ...plan.services.flatMap(s => [...s.replicas, s.minimumReady, s.surge, s.pool]),
    plan.ingress.httpPort, plan.ingress.sessionPort, plan.ingress.transactionPort, plan.ingress.writerPort].some(n => !Number.isInteger(n) || n < 0)
  // A late response only describes the exact draft the user submitted.
  const report = !changedSource && !unavailable && check.variables === plan ? check.data : undefined
  const change = (patch: Partial<Plan>) => setPlan(old => ({ ...old, ...patch }))
  return <>
    {changedSource && <p role="alert">The selected backup source has changed. <Link className="underline" to="/ha/backups">Review the current recovery points</Link> before continuing.</p>}
    {!loaded && recovery && eligible && plan.recoveryPointId === recovery.point &&
      <p className="text-sm">Migration source · {source.slug} · {plan.recoveryPointId}. Run preflight to recheck the recovery point.</p>}
    <div className="grid min-w-0 items-start gap-5 xl:grid-cols-[minmax(0,1.8fr)_minmax(20rem,1fr)]">
      <Card className="min-w-0">
        <CardContent className="min-w-0">
          <PlanFields inventory={inventory} plan={plan} change={change} />
        </CardContent>
      </Card>
      <aside className="min-w-0 space-y-4" aria-label="Plan review">
        <Card>
          <CardHeader>
            <div className="flex flex-wrap items-center justify-between gap-2">
              <CardTitle>Plan review</CardTitle>
              <Button variant="ghost" size="sm" disabled={refreshing || check.isPending} onClick={() => { check.reset(); refresh() }}>
                <RefreshCw className={refreshing ? 'animate-spin' : ''} />Refresh inventory
              </Button>
            </div>
          </CardHeader>
          <CardContent className="space-y-4">
            <dl className="grid grid-cols-2 gap-3">
              <Metric label="Selected seats" value={matched.length + ' / 3'} />
              <Metric label="PostgreSQL limit" value={plan.budget.maxConnections} />
            </dl>
            <p className="text-[13px] text-muted-foreground">{loaded
              ? 'Loaded the reserved plan. Editing this draft leaves the reservation unchanged. Run preflight to check your changes.'
              : 'Inputs start with example values. Replace them with measured requirements before interpreting the margins.'}</p>
            <Button className="w-full" disabled={changedSource || refreshing || unavailable || stale || invalid || check.isPending}
              onClick={() => check.mutate(plan)}>
              {check.isPending ? <Spinner /> : <ClipboardCheck />}{check.isPending ? 'Checking plan…' : 'Run preflight'}
            </Button>
            <div role="status" aria-live="polite">
              {stale && <p className="text-destructive">Reselect changed nodes before checking.</p>}
              {invalid && <p className="text-destructive">Enter whole numbers in Routing and Capacity.</p>}
              {!check.isPending && check.variables && check.variables !== plan && <p>Plan changed. Run preflight again for updated results.</p>}
              {report && <p className="font-medium">{report.issues.length ? report.issues.length + (report.issues.length === 1 ? ' planning issue' : ' planning issues') : 'No model violations'} · <a className="text-primary underline" href="#capacity-results">View capacity</a></p>}
            </div>
            {check.isError && check.variables === plan && <Alert variant="destructive">
              <AlertTitle>Preflight unavailable</AlertTitle><AlertDescription>{check.error.message}</AlertDescription>
            </Alert>}
            {report && report.issues.length > 0 && <ul className="list-disc space-y-2 pl-4 text-[13px] marker:text-destructive">
              {report.issues.map((issue, i) => <li key={i}>{issue.message}</li>)}
            </ul>}
            {report && !refreshing && !stale && !invalid && matched.length === 3 && new Set(matched.map(m => m.nodeId)).size === 3 &&
              <ReserveAction plan={plan} report={report} reservations={reservations} />}
          </CardContent>
        </Card>
        <Card className="bg-muted/30">
          <CardContent className="space-y-2 text-[13px]">
            <h2 className="flex items-center gap-2 font-medium"><LockKeyhole className="size-4" />Production deployment locked</h2>
            <p className="text-muted-foreground">After allocating resources, you can create a private cluster from Clusters. Production release requires independent recovery, failover and load tests.</p>
            {report && <ul className="list-disc space-y-2 pl-4 text-muted-foreground">{report.releaseBlockers.map(item => <li key={item.code}>{item.message}</li>)}</ul>}
          </CardContent>
        </Card>
      </aside>
    </div>
    {report && <Results report={report} />}
  </>
}

function Metric({ label, value }: { label: string; value: string | number }) {
  return <div className="space-y-1">
    <dt className="text-xs text-muted-foreground">{label}</dt>
    <dd className="font-heading text-base font-semibold tabular-nums">{Number.isNaN(value) ? '—' : value}</dd>
  </div>
}

function Margin({ n }: { n: number }) {
  return <span className={n < 0 ? 'font-medium text-destructive' : 'tabular-nums'}>{n > 0 ? '+' + n : n}</span>
}

const gib = (n: number) => (n / 1024 ** 3).toFixed(1) + ' GiB'

function checkSeatCapacity(plan: Plan, rows?: SeatCapacity[]) {
  if (rows === undefined) return
  if (!Array.isArray(rows) || rows.length !== seats.length || rows.some((row, i) => {
    if (!row || row.seat !== seats[i] || row.nodeId !== plan.members[i].nodeId || typeof row.usable !== 'boolean') return true
    if (!row.usable && row.poolCapacity !== 0) return true
    if (![row.replicas, row.backend, row.poolClients, row.poolCapacity].every(n => Number.isSafeInteger(n) && n >= 0)) return true
    const r = row.resources
    return r !== undefined && (!r || ![r.cpuMilliSpare, r.memoryMiBSpare, r.diskGiBSpare].every(Number.isSafeInteger))
  })) throw new Error('Seat capacity does not match the submitted plan.')
}

function SeatBudgets({ rows }: { rows: SeatCapacity[] }) {
  return <Card>
    <CardHeader><CardTitle>Capacity by seat</CardTitle></CardHeader>
    <CardContent className="min-w-0 space-y-3">
      <Table aria-label="Seat capacity">
        <TableHeader><TableRow>
          {['Seat', 'Node', 'Replicas', 'DB connections', 'Pool clients', 'Usable pool capacity', 'CPU (m)', 'Memory (MiB)', 'Disk (GiB)'].map(label =>
            <TableHead key={label}>{label}</TableHead>)}
        </TableRow></TableHeader>
        <TableBody>{rows.map(row => <TableRow key={row.seat}>
          <TableCell>{row.seat}</TableCell>
          <TableCell>{row.nodeId || 'Unassigned'} · {row.usable ? 'Usable' : 'Unavailable'}</TableCell>
          <TableCell>{row.replicas}</TableCell><TableCell>{row.backend}</TableCell>
          <TableCell>{row.poolClients}</TableCell><TableCell>{row.poolCapacity}</TableCell>
          {row.resources ? <>
            <TableCell><Margin n={row.resources.cpuMilliSpare} /></TableCell>
            <TableCell><Margin n={row.resources.memoryMiBSpare} /></TableCell>
            <TableCell><Margin n={row.resources.diskGiBSpare} /></TableCell>
          </> : <TableCell colSpan={3}>Resource sample unavailable</TableCell>}
        </TableRow>)}</TableBody>
      </Table>
      <p className="text-xs text-muted-foreground">Steady service demand excludes global overhead, external clients and rollout overlap. CPU, memory and disk show measured free resources minus planned reserves. Negative values indicate shortfalls.</p>
    </CardContent>
  </Card>
}

function Results({ report: r }: { report: Report }) {
  const c = r.connections
  return <section id="capacity-results" aria-label="Capacity results" className="min-w-0 scroll-mt-20 space-y-4">
    <div className="flex flex-wrap items-center justify-between gap-2">
      <h2 className="font-heading text-base font-semibold">Capacity results</h2>
      <time className="text-xs text-muted-foreground" dateTime={r.checkedAt}>Checked {new Date(r.checkedAt).toLocaleString()}</time>
    </div>
    <Card className="min-w-0">
      <CardHeader>
        <CardTitle>Connection budget</CardTitle>
        <p className="text-muted-foreground">Every planned replica and concurrent rollout extra counts against the limit. Pooled clients consume Supavisor slots. Only its backend and internal pools consume PostgreSQL slots.</p>
      </CardHeader>
      <CardContent className="min-w-0 space-y-4">
        <dl className="grid grid-cols-2 gap-4 md:grid-cols-3 xl:grid-cols-6">
          <Metric label="Steady connections" value={c.steady} />
          <Metric label="Rollout overlap" value={c.overlap} />
          <Metric label="Reconnect reserve" value={c.reconnect} />
          <Metric label="Operations reserve" value={c.operations} />
          <Metric label="PostgreSQL headroom" value={c.headroom} />
          <Metric label="Pool clients / slots" value={c.poolClients + ' / ' + c.poolCapacity} />
        </dl>
        <Table aria-label="Service budgets">
          <TableHeader><TableRow>{['Service', 'Usable / planned', 'Min', 'Extra', 'DB slots', 'Pool clients', 'After one loss'].map(label => <TableHead key={label}>{label}</TableHead>)}</TableRow></TableHeader>
          <TableBody>{r.services.map(s => <TableRow key={s.name}>
            <TableCell>{serviceLabels[s.name]}</TableCell><TableCell>{s.usable} / {s.planned}</TableCell>
            <TableCell>{s.minimumReady}</TableCell><TableCell>{s.surge}</TableCell>
            <TableCell>{s.backend}</TableCell><TableCell>{s.poolClients}</TableCell><TableCell><Margin n={s.oneLossMargin} /></TableCell>
          </TableRow>)}</TableBody>
        </Table>
        <p className="text-xs text-muted-foreground">After one loss shows serving replicas above or below the minimum. Extra replicas consume connections during rollout and add no guaranteed serving capacity.</p>
      </CardContent>
    </Card>
    {r.capacityBySeat && <SeatBudgets rows={r.capacityBySeat} />}
    {r.reconnectPlan && <ReconnectBudget key={r.checkedAt} plan={r.reconnectPlan} domains={r.domainLoss} />}
    <Card className="min-w-0">
      <CardHeader>
        <CardTitle>Failure domain loss</CardTitle>
        <p className="text-muted-foreground">Each scenario removes every member of one domain. Negative margins indicate a shortfall at the planned peak.</p>
      </CardHeader>
      <CardContent className="grid min-w-0 gap-4 lg:grid-cols-3">
        {!r.domainLoss.length && <p>Select enrolled members to simulate a domain outage.</p>}
        {r.domainLoss.map(d => <article key={d.domain} className="space-y-3 rounded-lg border p-4">
          <h3 className="font-medium">Without {d.domain}</h3>
          <p className="text-xs text-muted-foreground">{d.survivingMembers} voters · {d.http} HTTP · {d.sql} SQL · {d.writer} writer</p>
          <dl className="space-y-1.5">
            <div className="flex justify-between gap-2"><dt>Pool client margin</dt><dd><Margin n={d.poolMargin} /></dd></div>
            {r.services.map(s => <div key={s.name} className="flex justify-between gap-2">
              <dt>{serviceLabels[s.name]}</dt><dd><Margin n={d.serviceMargins[s.name]} /></dd>
            </div>)}
          </dl>
        </article>)}
      </CardContent>
    </Card>
    {!!r.members.length && <Card>
      <CardHeader><CardTitle>Agent checks</CardTitle></CardHeader>
      <CardContent className="divide-y text-[13px]">{r.members.map(m => {
        const host = m.resources
        return <article key={m.id} className="space-y-2 py-3 first:pt-0 last:pb-0">
          <h3 className="flex flex-wrap items-center gap-2 font-medium">{m.id}<Badge variant="secondary">{m.usable ? 'Counted' : 'Excluded'}</Badge></h3>
          {host && <p>{(host.cpuCores * (1 - host.cpuPercent / 100)).toFixed(1)} idle cores · {gib(host.memoryTotalBytes - host.memoryUsedBytes)} free memory · {gib(host.diskTotalBytes - host.diskUsedBytes)} free disk · {new Date(host.collectedAt).toLocaleString()}</p>}
          <p className="text-muted-foreground">Free ports checked · {m.freePorts.join(', ') || 'None confirmed'}</p>
          <p className="text-muted-foreground">Agent SHA-256 · <code>{m.agentSha256 ?? 'Unverified'}</code></p>
        </article>
      })}</CardContent>
    </Card>}
    {r.recovery && <Card>
      <CardHeader><CardTitle>Recovery evidence</CardTitle></CardHeader>
      <CardContent className="space-y-2 text-[13px]">
        <p>Local point {r.recovery.backupId} · Revision {r.recovery.revision} · {new Date(r.recovery.createdAt).toLocaleString()}</p>
        <p>PostgreSQL {Math.trunc(r.recovery.postgresVersion / 10000)}.{r.recovery.postgresVersion % 10000} · <code>{r.recovery.imageId}</code></p>
        <p>Template SHA-256 · <code>{r.recovery.templateSha256}</code></p>
        <p className="text-muted-foreground">Manager matched the recorded manifest. Archive availability and off-host restoration require separate verification.</p>
      </CardContent>
    </Card>}
  </section>
}
