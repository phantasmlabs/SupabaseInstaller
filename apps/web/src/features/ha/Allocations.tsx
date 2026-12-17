import { Download, LockKeyhole, RefreshCw, UnlockKeyhole } from 'lucide-react'
import { useState } from 'react'
import { AsyncState } from '@/components/app/AsyncState'
import { Alert, AlertDescription, AlertTitle } from '@/components/ui/alert'
import {
  AlertDialog, AlertDialogAction, AlertDialogCancel, AlertDialogContent, AlertDialogDescription,
  AlertDialogFooter, AlertDialogHeader, AlertDialogTitle,
} from '@/components/ui/alert-dialog'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Spinner } from '@/components/ui/spinner'
import { downloadJSON, Seat } from './PlanDetails'
import { ServerIdentity } from './ServerIdentity'
import { seats, type HAAllocation, type HAStage } from './types'
import { canAllocate } from './useAllocations'
import type { Reservations } from './useReservations'
import { matchesAllocation } from './useServers'

const hint = 'text-[13px] leading-5 text-muted-foreground'

function ConfirmAction({ release, retired, target, pending, disabled, confirm }: {
  release?: boolean; retired?: { slug: string; host: string }; target: string; pending: boolean; disabled: boolean; confirm: () => void
}) {
  const [open, setOpen] = useState(false)
  return <>
    <Button size="sm" variant={release ? 'destructive' : 'default'} disabled={disabled} onClick={() => setOpen(true)}>
      {pending ? <Spinner /> : release ? <UnlockKeyhole /> : <LockKeyhole />}
      {release ? 'Release allocation' : 'Allocate resources'}
    </Button>
    <AlertDialog open={open} onOpenChange={setOpen}>
      <AlertDialogContent className="max-h-[90dvh] overflow-y-auto [overflow-wrap:anywhere]">
        <AlertDialogHeader>
          <AlertDialogTitle>{release ? 'Release this allocation?' : 'Keep this allocation until released?'}</AlertDialogTitle>
          <AlertDialogDescription>
            {release ? <>Manager will free the ports and capacity held for <strong>{target}</strong>.
              {retired && <> The slug <strong>{retired.slug}</strong> and HTTP host <strong>{retired.host}</strong> will become available.</>}
              {' '}Projects and data will stay unchanged.</>
              : <>Manager will hold the ports and capacity for <strong>{target}</strong> without an expiry date.
                This only affects Manager records. It starts no project and automatically cleans up the staged files on all three Agents.</>}
          </AlertDialogDescription>
        </AlertDialogHeader>
        <AlertDialogFooter>
          <AlertDialogCancel>Cancel</AlertDialogCancel>
          <AlertDialogAction variant={release ? 'destructive' : 'default'} disabled={disabled}
            onClick={() => { setOpen(false); confirm() }}>
            {release ? 'Confirm release' : 'Confirm allocation'}
          </AlertDialogAction>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>
  </>
}

export function AllocateAction({ stage, reservations }: { stage: HAStage; reservations: Reservations }) {
  const { active, list, stages, allocations, now } = reservations
  const { create, release } = allocations
  const item = active.find(r => r.id === stage.reservationId)
  if (!list.isSuccess || !item || !canAllocate(stage, item, now) ||
    allocations.list.data?.some(a => a.stageId === stage.id)) return null
  const failedCheck = stages.recheck.isError && stages.recheck.variables.id === stage.id
  return <ConfirmAction target={item.plan.ingress.httpHost || item.id}
    disabled={!allocations.ready || !stages.ready || list.fetchStatus !== 'idle' || failedCheck}
    pending={create.isPending && create.variables.stage.id === stage.id}
    confirm={() => { release.reset(); stages.discard.reset(); create.mutate({ stage, reservation: item }) }} />
}

export function PersistentAllocations({ reservations, allocationId }: { reservations: Reservations; allocationId?: string }) {
  const { list, create, release, busy, recheck, servers } = reservations.allocations
  const refresh = () => {
    create.reset()
    release.reset()
    recheck.reset()
    servers.prepare.reset()
    servers.verify.reset()
    servers.retire.reset()
    servers.trust.refresh()
    servers.workspaces.refresh()
    servers.dcs.refresh()
    void list.refetch()
    void servers.list.refetch()
  }
  return <section aria-label="Persistent allocations" className="min-w-0">
    <Card>
      <CardHeader>
        <div className="flex flex-wrap items-center justify-between gap-2">
          <CardTitle>Persistent allocations</CardTitle>
          <Button variant="ghost" size="sm" disabled={list.isFetching || servers.list.isFetching || busy} onClick={refresh}>
            <RefreshCw className={list.isFetching || servers.list.isFetching ? 'animate-spin' : ''} />Refresh allocations
          </Button>
        </div>
        <p className={hint}>Manager holds ports and capacity until you release them. No project starts and no host ports are opened.</p>
      </CardHeader>
      <CardContent className="min-w-0 space-y-3">
        {list.isLoading && <AsyncState variant="loading" />}
        {list.isError && <AsyncState variant="error" title="Allocations unavailable"
          description="Refresh allocations before allocating, rechecking or releasing resources." onRetry={busy ? undefined : refresh} />}
        {servers.list.isError && <AsyncState variant="error" title="Server identities unavailable"
          description="Refresh allocations to confirm server identities before preparing, retiring or releasing resources."
          onRetry={busy ? undefined : refresh} />}
        {(servers.prepare.isError || servers.retire.isError) && <Alert variant="destructive">
          <AlertTitle>{servers.prepare.isError ? 'Preparation could not be confirmed' : 'Retirement could not be confirmed'}</AlertTitle>
          <AlertDescription>
            <p>{servers.prepare.error?.message ?? servers.retire.error?.message}</p>
            <p>The request may have completed. Check the server identity before retrying.</p>
          </AlertDescription>
        </Alert>}
        {(create.isError || release.isError) && <Alert variant="destructive">
          <AlertTitle>{create.isError ? 'Allocation could not be confirmed' : 'Release could not be confirmed'}</AlertTitle>
          <AlertDescription>
            <p>{create.error?.message ?? release.error?.message}</p>
            <p>The request may have completed. Check allocations and cleanup status before retrying.</p>
          </AlertDescription>
        </Alert>}
        {list.isSuccess && !list.data.length && <p className={hint} role="status">No persistent allocations.</p>}
        {list.data?.filter(item => !allocationId || item.id === allocationId).map(item => <Allocation key={item.id} item={item} reservations={reservations} />)}
      </CardContent>
    </Card>
  </section>
}

function Allocation({ item, reservations }: { item: HAAllocation; reservations: Reservations }) {
  const { stages, allocations } = reservations
  const { release, recheck, create, servers } = allocations
  const server = servers.list.data?.find(s => s.id === item.id)
  const mismatch = server && !matchesAllocation(server, item)
  const retired = server?.state === 'retired'
  const cleanup = stages.active.some(stage => stage.id === item.stageId)
  const disabled = cleanup || !stages.ready || !allocations.ready || !servers.ready || !!mismatch
  const checked = recheck.variables?.id === item.id && recheck.variables.configSha256 === item.configSha256
  return <article id={'allocation-' + item.id} className="min-w-0 scroll-mt-20 space-y-3 rounded-lg border p-3">
    <div className="flex flex-wrap items-start justify-between gap-3">
      <div className="min-w-0 space-y-1">
        <div className="flex flex-wrap items-center gap-2">
          <Badge variant="secondary">Allocated</Badge>
          <h3 className="font-medium">{item.scope}</h3>
        </div>
        <p className={hint}>Allocated <time dateTime={item.createdAt}>{new Date(item.createdAt).toLocaleString()}</time> · No expiry</p>
        <p className={hint}>Allocation <code>{item.id}</code></p>
      </div>
      <div className="flex flex-wrap gap-2">
        {!retired && <Button size="sm" variant="outline" disabled={!allocations.ready || !servers.ready || !!mismatch} onClick={() => downloadJSON(item, 'allocation-' + item.id + '.json')}>
          <Download />Download configuration
        </Button>}
        {!retired && <Button size="sm" variant="outline" disabled={disabled} onClick={() => recheck.mutate(item)}>
          {checked && recheck.isPending ? <Spinner /> : <RefreshCw />}Recheck allocation
        </Button>}
        <ConfirmAction key={server?.state ?? 'unprepared'} release target={item.scope}
          retired={retired && !mismatch ? { slug: server.slug, host: item.plan.ingress.httpHost } : undefined}
          disabled={disabled || server?.state === 'prepared'} pending={release.isPending && release.variables === item.id}
          confirm={() => { create.reset(); recheck.reset(); servers.retire.reset(); release.mutate(item.id) }} />
      </div>
    </div>
    {cleanup && <p className={hint}>Finish <a className="text-primary underline" href={'#stage-' + item.stageId}>staged file cleanup</a> before preparing a server, rechecking or releasing this allocation.</p>}
    {stages.list.isError && <p className={hint}>Refresh stages to confirm cleanup before preparing a server, rechecking or releasing this allocation.</p>}
    {!retired && checked && recheck.isSuccess && !disabled && <p className={hint} role="status">
      Allocation verified at {new Date(recheck.data).toLocaleTimeString()}.
    </p>}
    {!retired && checked && recheck.isError && <Alert variant="destructive">
      <AlertTitle>Allocation check failed</AlertTitle><AlertDescription>{recheck.error.message}</AlertDescription>
    </Alert>}
    <div className="grid min-w-0 gap-3 lg:grid-cols-3">
      {item.plan.members.map((member, index) => <Seat key={member.nodeId} plan={item.plan} index={index}
        initialization={server?.state === 'prepared' && !mismatch && servers.list.isSuccess ? server.members[index].initialization : undefined}
        sha256={item.members.find(m => m.seat === seats[index])?.sha256} />)}
    </div>
    <div className="space-y-1 border-t pt-3">
      <p className={hint}>Manager record SHA-256 <code className="break-all">{item.configSha256}</code></p>
      {!retired && <p className={hint}>Manager checks the saved configuration with this digest. The JSON file includes the allocation and digest, with no credentials.</p>}
    </div>
    {servers.list.isSuccess && (mismatch ? <Alert variant="destructive">
      <AlertTitle>Server identity mismatch</AlertTitle>
      <AlertDescription>The startup manifest does not match this allocation. Refresh allocations before taking further action.</AlertDescription>
    </Alert> : <ServerIdentity key={server?.manifestSha256 ?? 'unprepared'} item={item} server={server} servers={servers} disabled={disabled} now={reservations.now} />)}
  </article>
}
