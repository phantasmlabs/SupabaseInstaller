import { FolderSync, RefreshCw, Trash2 } from 'lucide-react'
import { AsyncState } from '@/components/app/AsyncState'
import { Alert, AlertDescription, AlertTitle } from '@/components/ui/alert'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Spinner } from '@/components/ui/spinner'
import { AllocateAction } from './Allocations'
import type { HAReservation, HAStage } from './types'
import type { Reservations } from './useReservations'
import type { Stages } from './useStages'

const stageLabels = { staging: 'Staging', staged: 'Staged', discarding: 'Cleanup pending', discarded: 'Removed' }
const memberLabels = { pending: 'Pending', staged: 'Staged', verified: 'Verified when staged', discarded: 'Removed' }
const hint = 'text-[13px] leading-5 text-muted-foreground'

export function StageAction({ item, stages, verified, disabled }: {
  item: HAReservation; stages: Stages; verified: boolean; disabled: boolean
}) {
  const current = stages.active.find(s => s.reservationId === item.id)
  const pending = stages.create.isPending && stages.create.variables.id === item.id
  if (current) return <p className={hint} role="status">
    <a className="text-primary underline" href={'#stage-' + current.id}>View staged configuration</a>
    {' · '}Clean up the files before releasing this reservation.
  </p>
  if (!verified) return null
  return <div className="space-y-2 border-t pt-3">
    <p className={hint}>Write configuration files to isolated directories on all three Agents. This includes no credentials and starts no containers.</p>
    <Button disabled={disabled || !stages.ready} onClick={() => { stages.discard.reset(); stages.create.mutate(item) }}>
      {pending ? <Spinner /> : <FolderSync />}{pending ? 'Staging…' : 'Stage configuration'}
    </Button>
  </div>
}

export function StagedConfigurations({ reservations }: { reservations: Reservations }) {
  const { stages } = reservations
  const { list, active, busy, create, discard } = stages
  return <section aria-label="Staged configurations" className="min-w-0">
    <Card>
      <CardHeader>
        <div className="flex flex-wrap items-center justify-between gap-2">
          <CardTitle>Staged configurations</CardTitle>
          <Button variant="ghost" size="sm" disabled={list.isFetching || busy} onClick={() => { create.reset(); discard.reset(); stages.recheck.reset(); void list.refetch() }}>
            <RefreshCw className={list.isFetching ? 'animate-spin' : ''} />Refresh stages
          </Button>
        </div>
        <p className={hint}>Files remain on the Agents until cleanup succeeds, even after a reservation expires.</p>
      </CardHeader>
      <CardContent className="min-w-0 space-y-3">
        {list.isLoading && <AsyncState variant="loading" />}
        {list.isError && <AsyncState variant="error" title="Staging status unavailable"
          description="Refresh stages before staging or releasing a reservation." onRetry={() => void list.refetch()} />}
        {create.isError && <Alert variant="destructive">
          <AlertTitle>Staging failed</AlertTitle><AlertDescription>{create.error.message}</AlertDescription>
        </Alert>}
        {discard.isError && <Alert variant="destructive">
          <AlertTitle>Cleanup could not be confirmed</AlertTitle><AlertDescription>{discard.error.message}</AlertDescription>
        </Alert>}
        {discard.isSuccess && !create.isPending && !active.some(s => s.id === discard.variables) &&
          <p className={hint} role="status">Configuration removed from all three Agents.</p>}
        {list.isSuccess && !active.length && !discard.isSuccess && <p className={hint}>No staged configurations.</p>}
        {active.map(stage => <StageRecord key={stage.id} stage={stage} reservations={reservations} />)}
      </CardContent>
    </Card>
  </section>
}

function StageRecord({ stage, reservations }: { stage: HAStage; reservations: Reservations }) {
  const { stages, now } = reservations
  const expired = Date.parse(stage.expiresAt) <= now
  const { discard, recheck } = stages
  const checked = recheck.variables?.id === stage.id
  const checkable = !expired && stage.state === 'staged'
  const removing = discard.isPending && discard.variables === stage.id
  const retry = stage.state === 'discarding' || (discard.isError && discard.variables === stage.id)
  return <article id={'stage-' + stage.id} className="min-w-0 scroll-mt-20 space-y-3 rounded-lg border p-3">
    <div className="flex flex-wrap items-start justify-between gap-3">
      <div className="min-w-0 space-y-1">
        <div className="flex flex-wrap items-center gap-2">
          <Badge variant={retry ? 'destructive' : 'secondary'}>{stageLabels[stage.state]}</Badge>
          {expired && <Badge variant="outline">Reservation expired</Badge>}
          <time className={hint} dateTime={stage.updatedAt}>Updated {new Date(stage.updatedAt).toLocaleString()}</time>
        </div>
        <p className={hint}>Reservation <code>{stage.reservationId}</code></p>
      </div>
      <div className="flex flex-wrap gap-2">
        <AllocateAction stage={stage} reservations={reservations} />
        {checkable && <Button size="sm" variant="outline" disabled={!stages.ready} onClick={() => recheck.mutate(stage)}>
          {checked && recheck.isPending ? <Spinner /> : <RefreshCw />}Recheck files
        </Button>}
        <Button size="sm" variant="outline" disabled={!stages.ready || stage.state === 'staging'} onClick={() => { recheck.reset(); stages.create.reset(); discard.mutate(stage.id) }}>
          {removing ? <Spinner /> : <Trash2 />}{removing ? 'Cleaning up…' : retry ? 'Retry cleanup' : 'Clean up'}
        </Button>
      </div>
    </div>
    {checked && checkable && recheck.isSuccess &&
      <p className={hint} role="status">All three files matched at {new Date(recheck.data).toLocaleTimeString()}.</p>}
    {checked && checkable && recheck.isError && <Alert variant="destructive">
      <AlertTitle>File check failed</AlertTitle><AlertDescription>{recheck.error.message}</AlertDescription>
    </Alert>}
    <div className="grid min-w-0 gap-3 lg:grid-cols-3">
      {stage.members.map(m => <div className="min-w-0 space-y-1 rounded-md bg-muted/40 p-3" key={m.seat}>
        <p className="font-medium">Seat {m.seat} · {m.nodeId}</p>
        <p className={hint}>{memberLabels[m.state]}</p>
        {m.sha256 && <p className="text-xs text-muted-foreground">SHA-256 <code className="break-all">{m.sha256}</code></p>}
      </div>)}
    </div>
  </article>
}
