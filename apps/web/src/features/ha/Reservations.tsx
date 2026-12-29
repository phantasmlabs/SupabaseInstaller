import { useMutation } from '@tanstack/react-query'
import { CalendarClock, ChevronDown, ClipboardCheck, Download, FolderOpen, RefreshCw, X } from 'lucide-react'
import { AsyncState } from '@/components/app/AsyncState'
import { Alert, AlertDescription, AlertTitle } from '@/components/ui/alert'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Spinner } from '@/components/ui/spinner'
import { PersistentAllocations } from './Allocations'
import { Seat, downloadJSON } from './PlanDetails'
import { StageAction, StagedConfigurations } from './StagedConfigurations'
import { canReserve, verifyReservation, type Reservations } from './useReservations'
import { seats, type HAReservation, type Plan, type Report } from './types'

const hint = 'text-[13px] leading-5 text-muted-foreground'

export function ReserveAction({ plan, report, reservations }: {
  plan: Plan; report: Report; reservations: Reservations
}) {
  if (!canReserve(plan, report)) return null
  const { reserve, active, setOpen, setSelected } = reservations
  const created = reserve.variables === plan && active.find(item => item.id === reserve.data?.id)
  return <div className="space-y-3 border-t pt-4">
    <p className={hint}>{!plan.sourceProjectId && 'A new project can reserve without a recovery point. '}
      Manager holds the selected ports for 15 minutes. Production deployment stays locked.</p>
    {created ? <p role="status">
      Reserved until <time dateTime={created.expiresAt}>{new Date(created.expiresAt).toLocaleTimeString()}</time>.{' '}
      <a className="font-medium text-primary underline" href="#ha-reservations"
        onClick={() => { setOpen(true); setSelected(created.id) }}>Review reservation</a>
    </p> :
      <Button className="w-full" disabled={reserve.isPending} onClick={() => reserve.mutate(plan)}>
        {reserve.isPending ? <Spinner /> : <CalendarClock />}{reserve.isPending ? 'Reserving…' : 'Reserve for 15 min'}
      </Button>}
    {reserve.isError && reserve.variables === plan && <Alert variant="destructive">
      <AlertTitle>Reservation failed</AlertTitle><AlertDescription>{reserve.error.message}</AlertDescription>
    </Alert>}
  </div>
}

export function ReservationsPanel({ reservations, load }: {
  reservations: Reservations; load?: (item: HAReservation) => void
}) {
  const { list, active, selected, setSelected, release } = reservations
  return <section id="ha-reservations" className="min-w-0 scroll-mt-20 space-y-4" aria-label="Reservations">
    <Card>
      <CardHeader>
        <div className="flex flex-wrap items-center justify-between gap-2">
          <CardTitle>Port reservations</CardTitle>
          <Button variant="ghost" size="sm" disabled={list.isFetching || release.isPending}
            onClick={() => void list.refetch()}><RefreshCw className={list.isFetching ? 'animate-spin' : ''} />Refresh reservations</Button>
        </div>
        <p className={hint}>Reservations expire after 15 minutes. They do not start services or enable production deployment.</p>
      </CardHeader>
      <CardContent className="min-w-0 space-y-3">
        {list.isLoading && <AsyncState variant="loading" />}
        {list.isError && <AsyncState variant="error" title="Reservations unavailable" description={list.error.message}
          onRetry={() => void list.refetch()} />}
        {release.isError && <Alert variant="destructive">
          <AlertTitle>Release failed</AlertTitle><AlertDescription>{release.error.message}</AlertDescription>
        </Alert>}
        {list.isSuccess && !active.length && <p className={hint} role="status">No active reservations.</p>}
        {active.map(item => {
          const expanded = selected === item.id
          return <article key={item.id} className="min-w-0 rounded-lg border">
            <button type="button" className="flex w-full min-w-0 items-center justify-between gap-3 rounded-lg p-3 text-left hover:bg-muted/40 focus-visible:ring-2 focus-visible:ring-ring"
              aria-expanded={expanded} onClick={() => setSelected(expanded ? '' : item.id)}>
              <span className="grid min-w-0 gap-1 sm:flex sm:flex-wrap sm:items-center sm:gap-x-3">
                <span className="font-medium">{item.plan.ingress.httpHost || item.id}</span>
                <time className={hint} dateTime={item.expiresAt}>Expires {new Date(item.expiresAt).toLocaleTimeString()}</time>
              </span>
              <ChevronDown className={'size-4 shrink-0 ' + (expanded ? 'rotate-180' : '')} />
            </button>
            {expanded && <ReservationDetails item={item} load={load} reservations={reservations} />}
          </article>
        })}
      </CardContent>
    </Card>
    <StagedConfigurations reservations={reservations} />
    <PersistentAllocations reservations={reservations} />
  </section>
}

function ReservationDetails({ item, load, reservations }: {
  item: HAReservation; load?: (item: HAReservation) => void; reservations: Reservations
}) {
  const { release, stages } = reservations
  const holdsFiles = stages.active.some(s => s.reservationId === item.id)
  const verify = useMutation({ mutationFn: verifyReservation, networkMode: 'always', retry: false })
  const pending = release.isPending || verify.isPending || stages.busy
  const result = verify.data
  const { budget } = item.plan
  const c = (result?.report ?? item.report).connections
  return <div className="min-w-0 space-y-4 border-t p-3">
    <div className="flex flex-wrap items-start justify-between gap-3">
      <div className="min-w-0 space-y-1">
        <p className="font-medium">{item.plan.sourceProjectId ? 'Source project ' + item.plan.sourceProjectId : 'New project'}
          {' · '}{item.plan.replication === 'strict_sync' ? 'Strict synchronous' : 'Asynchronous'}</p>
        {item.report.recovery && <p className={hint}>Local point {item.report.recovery.backupId} · Revision {item.report.recovery.revision}</p>}
        <p className={hint}>Reserved {new Date(item.createdAt).toLocaleString()} · <code>{item.id}</code></p>
      </div>
      <div className="flex flex-wrap gap-2">
        <Button variant="outline" size="sm" disabled={pending || !load} onClick={() => load?.(item)}>
          <FolderOpen />Load plan
        </Button>
        <Button variant="outline" size="sm" disabled={pending} onClick={() => verify.mutate(item)}>
          {verify.isPending ? <Spinner /> : <ClipboardCheck />}{verify.isPending ? 'Verifying…' : 'Verify again'}
        </Button>
        <Button variant="destructive" size="sm" disabled={pending || holdsFiles || !stages.ready} onClick={() => { verify.reset(); release.mutate(item.id) }}>
          {release.isPending ? <Spinner /> : <X />}{release.isPending ? 'Releasing…' : 'Release'}
        </Button>
      </div>
    </div>
    {verify.isError && <Alert variant="destructive">
      <AlertTitle>Verification unavailable</AlertTitle><AlertDescription>{verify.error.message}</AlertDescription>
    </Alert>}
    {result && <div className="space-y-2" role="status">
      <div className="flex flex-wrap items-center gap-2">
        <Badge variant={result.verified ? 'secondary' : 'destructive'}>{result.verified ? 'Reservation verified' : 'Verification failed'}</Badge>
        <time className={hint} dateTime={result.report.checkedAt}>Checked {new Date(result.report.checkedAt).toLocaleString()}</time>
      </div>
      {result.verified && result.databasePreview && <div className="flex flex-wrap items-center gap-2">
        <Button variant="outline" size="sm" onClick={() => downloadJSON(result.databasePreview!, 'database-preview.json')}>
          <Download />Download preview JSON
        </Button>
        <span className={hint}>For an isolated database lab only. This preview cannot deploy a cluster.</span>
      </div>}
      {!result.verified && result.report.issues.map((issue, index) => <p key={index} className={hint}>{issue.message}</p>)}
    </div>}
    <StageAction item={item} stages={stages} verified={result?.verified === true} disabled={pending} />
    <p className={hint}>Pooled SQL · <code>{item.plan.ingress.sqlHost}</code> · Primary-only writer · <code>{item.plan.ingress.writerHost}</code></p>
    <div className="grid min-w-0 gap-3 lg:grid-cols-3">
      {item.plan.members.map((m, index) => <Seat key={m.nodeId} plan={item.plan} index={index}
        checked={result?.members.find(member => member.seat === seats[index])} />)}
    </div>
    <div className="grid min-w-0 gap-3 border-t pt-3 md:grid-cols-2">
      <div>
        <h3 className="font-medium">Required per node</h3>
        <p className={hint}>{budget.freeCores} idle cores · {budget.freeMemoryGiB} GiB free memory · {budget.freeDiskGiB} GiB free disk</p>
      </div>
      <div>
        <h3 className="font-medium">Connection budget</h3>
        <p className={hint}>{c.limit} PostgreSQL slots · {c.headroom} spare · {c.poolClients} / {c.poolCapacity} pool clients</p>
        <p className={hint}>{c.steady} steady · {c.overlap} rollout · {c.reconnect} reconnect · {c.operations} operations</p>
      </div>
    </div>
  </div>
}
