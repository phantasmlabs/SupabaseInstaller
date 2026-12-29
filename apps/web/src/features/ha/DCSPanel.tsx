import { Play, RefreshCw, ShieldCheck, Square } from 'lucide-react'
import { useState } from 'react'
import { APIError } from '@/api/client'
import { Alert, AlertDescription, AlertTitle } from '@/components/ui/alert'
import {
  AlertDialog, AlertDialogAction, AlertDialogCancel, AlertDialogContent, AlertDialogDescription,
  AlertDialogFooter, AlertDialogHeader, AlertDialogTitle,
} from '@/components/ui/alert-dialog'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Spinner } from '@/components/ui/spinner'
import type { useStandbys } from './useStandbys'
import type { HADCS } from './types'
import { matchesInputs, startMargin, type DCSInputs, type useDCS } from './useDCS'
import { SeedPanel } from './SeedPanel'
import { PrimaryPanel } from './PrimaryPanel'
import type { usePrimaries } from './usePrimaries'
import { matchesSeed, type useSeeds } from './useSeeds'
import { matchesServer } from './useServerFiles'

const hint = 'text-[13px] leading-5 text-muted-foreground'
const stages = { starting: 'Starting', running: 'Running', stopping: 'Shutdown pending' }
const progress = { pending: 'Pending', started: 'Started', stopped: 'Stopped' }
const advice: Record<string, string> = {
  HA_DCS_FAILED: 'Check the private network, image and data directories on all three Agents.',
  HA_DCS_UNSUPPORTED: 'Check the etcd runtime settings and version of each Agent.',
  HA_DCS_CHANGED: 'Check Agent connectivity and certificate expiry.',
  HA_DCS_CLEANUP_PENDING: 'Restore the original Agents and retry shutdown. Data is preserved.',
  HA_DCS_CONFLICT: 'Refresh allocations and check the workspace and certificate status.',
}

export function DCSPanel({ server, trust, workspace, run, dcs, seeds, primaries, standbys, strict, disabled, now }: DCSInputs & {
  standbys: ReturnType<typeof useStandbys>; primaries: ReturnType<typeof usePrimaries>; strict: boolean
  run?: HADCS; dcs: ReturnType<typeof useDCS>; seeds: ReturnType<typeof useSeeds>; disabled: boolean; now: number
}) {
  const [open, setOpen] = useState(false)
  const { action, list, refresh } = dcs
  const inputs = { server, trust, workspace }
  const mismatch = !matchesServer(trust, server) || !matchesServer(workspace, server) || (run && !matchesInputs(run, inputs))
  const remaining = Date.parse(trust.expiresAt) - now
  const locked = disabled || list.isFetching || (!run && remaining <= startMargin)
  const seed = seeds.list.data?.find(s => s.serverId === server.id)
  const primary = primaries.list.data?.find(p => p.serverId === server.id)
  const pinned = run?.state === 'running' && (!!primary || !primaries.list.isSuccess || primaries.list.isFetching)
  const request = action.variables?.server.id === server.id && action.variables.workspace.id === workspace.id &&
    action.variables.trust.id === trust.id ? action.variables : undefined
  const writing = request && request.kind !== 'verify' && action.isPending
  const verified = request && action.isSuccess && action.data && action.data.id === run?.id && run.state === 'running'
  const retry = run?.state === 'stopping' || (request?.kind === 'stop' && run?.id === request.run.id && action.isError)

  function confirm() {
    setOpen(false)
    action.mutate(run ? { kind: 'stop', ...inputs, run } : { kind: 'start', ...inputs })
  }

  return <section className="min-w-0 space-y-3 border-t pt-3" aria-label="etcd members">
    <div className="flex flex-wrap items-center justify-between gap-2">
      <div className="flex flex-wrap items-center gap-2">
        <h5 className="font-medium">etcd members</h5>
        {run && list.isSuccess && !mismatch && <Badge variant={retry ? 'destructive' : 'secondary'}>{stages[run.state]}</Badge>}
      </div>
      <Button variant="ghost" size="sm" onClick={refresh} disabled={list.isFetching || action.isPending}>
        <RefreshCw className={list.isFetching ? 'animate-spin' : ''} />Refresh etcd
      </Button>
    </div>
    {list.isPending ? <p role="status" className={hint}>Checking etcd status…</p> :
      list.isError || mismatch ? <Alert variant="destructive">
        <AlertTitle>Cannot confirm etcd status</AlertTitle>
        <AlertDescription>Refresh allocations to check the server, certificates and workspaces.</AlertDescription>
      </Alert> : list.data === null ? <p className={hint}>This Manager does not support etcd startup.</p> : <>
        <p className={hint}>Start etcd only on a dedicated private network. Starting etcd does not start PostgreSQL or route application traffic.
          {' '}Persistent etcd data blocks workspace cleanup and server retirement even after shutdown.</p>
        {run && <>
          <ul className="grid min-w-0 gap-3 lg:grid-cols-3" aria-label="etcd progress" aria-live="polite">
            {run.members.map(m => <li key={m.seat} className="min-w-0 rounded-md bg-muted/40 p-3">
              <p className="font-medium">Seat {m.seat} · {m.nodeId}</p>
              <p className={hint}>{progress[m.state]}</p>
            </li>)}
          </ul>
          <p className={hint}>Manager recorded this state at <time dateTime={run.updatedAt}>{new Date(run.updatedAt).toLocaleString()}</time>.
            {' '}Stop all members before removing certificates.</p>
        </>}
        {!run && remaining <= startMargin && <p className={hint}>Startup requires more than 10 minutes of certificate validity.</p>}
        <div className="flex flex-wrap gap-2">
          {run?.state === 'running' && <Button variant="outline" size="sm" disabled={locked || remaining <= 0}
            onClick={() => action.mutate({ kind: 'verify', ...inputs, run })}>
            {request?.kind === 'verify' && action.isPending ? <Spinner /> : <ShieldCheck />}Recheck etcd
          </Button>}
          <Button variant={run ? 'destructive' : 'outline'} size="sm" disabled={locked || pinned} onClick={() => setOpen(true)}>
            {writing ? <Spinner /> : run ? <Square /> : <Play />}
            {writing ? request.kind === 'start' ? 'Starting…' : 'Stopping…' : run ? retry ? 'Retry etcd shutdown' : 'Stop etcd' : 'Start etcd'}
          </Button>
        </div>
        {verified && action.data && remaining > 0 && <p role="status" className={hint}>
          All three etcd members verified at {new Date(action.data.checked).toLocaleTimeString()}.
        </p>}
        {request?.kind === 'stop' && action.isSuccess && !run &&
          <p role="status" className={hint}>All three etcd members stopped. Data was preserved.</p>}
        {request && action.isError && <Alert variant="destructive">
          <AlertTitle>{request.kind === 'verify' ? 'etcd check failed' : request.kind === 'start'
            ? 'etcd startup could not be confirmed' : 'etcd shutdown could not be confirmed'}</AlertTitle>
          <AlertDescription>{(action.error instanceof APIError && Object.hasOwn(advice, action.error.code) && advice[action.error.code]) ||
            'Refresh etcd status and check all three Agents before retrying.'}</AlertDescription>
        </Alert>}
        {run?.state === 'running' && <SeedPanel key={run.id} run={run} server={server} seeds={seeds}
          disabled={locked || pinned} expiresAt={trust.expiresAt} now={now} />}
        {run?.state === 'running' && <PrimaryPanel server={server} key={'primary-' + run.id + (primary?.id ?? '')} primaries={primaries} standbys={standbys} run={run}
          seed={seeds.list.isSuccess && seed?.state === 'initialized' && matchesSeed(seed, run) ? seed : undefined}
          disabled={locked || seeds.list.isFetching} strict={strict} expiresAt={trust.expiresAt} now={now} />}
        <AlertDialog open={open} onOpenChange={setOpen}>
          <AlertDialogContent className="max-h-[90dvh] overflow-y-auto [overflow-wrap:anywhere]">
            <AlertDialogHeader>
              <AlertDialogTitle>{run ? 'Stop all three etcd members?' : 'Start all three etcd members?'}</AlertDialogTitle>
              <AlertDialogDescription>
                {run ? <>Stopping etcd for <strong>{server.slug}</strong> interrupts coordination on all three nodes.
                  Manager keeps the data directories, configuration and certificates.</> :
                  <>Start only the three etcd members for <strong>{server.slug}</strong>. Each Agent will write persistent data.
                    Even after shutdown, this data blocks workspace cleanup and server retirement.
                    PostgreSQL will stay off and application traffic will remain disabled.</>}
                <span className="mt-2 block">{server.members.map(m => m.nodeId).join(' · ')}</span>
              </AlertDialogDescription>
            </AlertDialogHeader>
            <AlertDialogFooter>
              <AlertDialogCancel>Cancel</AlertDialogCancel>
              <AlertDialogAction variant="destructive" disabled={locked || pinned} onClick={confirm}>
                {run ? 'Confirm etcd shutdown' : 'Confirm etcd startup'}
              </AlertDialogAction>
            </AlertDialogFooter>
          </AlertDialogContent>
        </AlertDialog>
      </>}
  </section>
}
