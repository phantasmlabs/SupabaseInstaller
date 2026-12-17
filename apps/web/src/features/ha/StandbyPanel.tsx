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
import type { HADCS, HAPrimary, HAStandby } from './types'
import { startMargin } from './useDCS'
import { matchesStandby, type useStandbys } from './useStandbys'

const hint = 'text-[13px] leading-5 text-muted-foreground'
const advice: Record<string, string> = {
  HA_STANDBY_FAILED: 'Check the primary, replication connection and standby volumes before retrying.',
  HA_STANDBY_UNSUPPORTED: 'Check the Agent versions and Patroni images on the primary and standby.',
  HA_STANDBY_CHANGED: 'Check the database identity, replication connection and whether WAL replay is paused on this standby.',
  HA_STANDBY_CLEANUP_PENDING: 'Restore the original Agent and retry standby shutdown.',
  HA_STANDBY_CONFLICT: 'Refresh the primary and standby records before retrying.',
  HA_SERVER_KEYS_UNAVAILABLE: 'Check the Manager master key before retrying.',
}
const states = { starting: 'Starting', running: 'Running', stopping: 'Shutdown pending', stopped: 'Stopped' }

type Props = {
  primary: HAPrimary; run: HADCS; standbys: ReturnType<typeof useStandbys>
  strict: boolean; pinned: boolean; disabled: boolean; expiresAt: string; now: number
}

export function StandbyPanel(props: Props) {
  const { primary, run, standbys: { list, action }, disabled, expiresAt, now } = props
  const records = list.data?.filter(s => s.serverId === primary.serverId)
  const pending = action.isPending || list.isFetching
  return <section aria-label="PostgreSQL standbys" className="min-w-0 space-y-3 border-t pt-3">
    <div className="flex flex-wrap items-center justify-between gap-2">
      <h5 className="font-medium">PostgreSQL standbys</h5>
      <Button variant="ghost" size="sm" disabled={disabled || pending}
        onClick={() => { action.reset(); void list.refetch() }}>
        <RefreshCw className={list.isFetching ? 'animate-spin' : ''} />Refresh standbys
      </Button>
    </div>
    {list.isPending ? <p role="status" className={hint}>Checking standby status…</p> :
      list.isError || records?.some(s => !matchesStandby(s, primary, run)) ? <Alert variant="destructive">
        <AlertTitle>Cannot confirm standby status</AlertTitle>
        <AlertDescription>Refresh Patroni and standby records before stopping the primary.</AlertDescription>
      </Alert> : list.data === null ? <p className={hint}>This Manager does not support standby startup.</p> : <>
        <p className={hint}>Each standby streams WAL from seat A. Automatic promotion is disabled.
          Stop both standbys before stopping the primary.</p>
        {Date.parse(expiresAt) <= now + startMargin && <p className={hint}>Starting a standby requires more than 10 minutes of certificate validity.</p>}
        <div className="grid min-w-0 gap-3 lg:grid-cols-2">
          {(['B', 'C'] as const).map(seat => {
            const record = records?.find(s => s.seat === seat)
            return <StandbySeat key={seat + (record?.id ?? '')} {...props} disabled={disabled || pending} seat={seat} record={record} />
          })}
        </div>
      </>}
  </section>
}

function StandbySeat({ seat, record, primary, run, expiresAt, now, disabled, pinned, strict, standbys: { action } }:
  Props & { seat: HAStandby['seat']; record?: HAStandby }) {
  const [open, setOpen] = useState(false)
  const node = run.members[seat === 'B' ? 1 : 2].nodeId
  const inputs = { primary, run, seat, expiresAt }
  const request = action.variables?.primary.id === primary.id && action.variables.seat === seat ? action.variables : undefined
  const retry = record?.state === 'stopping' || (request?.kind === 'stop' && request.record.id === record?.id && action.isError)
  const remaining = Date.parse(expiresAt) - now
  const blocked = disabled || (!!record && pinned) || (!record && (remaining <= startMargin || primary.state !== 'running'))
  return <section aria-label={'Standby ' + seat} className="min-w-0 space-y-2 rounded-md bg-muted/40 p-3 [overflow-wrap:anywhere]">
    <div className="flex flex-wrap items-center justify-between gap-2">
      <p className="font-medium">Seat {seat} · {node}</p>
      <Badge variant={retry ? 'destructive' : 'secondary'}>{record ? states[record.state] : 'Inactive'}</Badge>
    </div>
    <div className="flex flex-wrap gap-2">
      {record?.state === 'running' && <Button variant="outline" size="sm"
        disabled={disabled || primary.state !== 'running' || remaining <= 0}
        onClick={() => action.mutate({ ...inputs, kind: 'verify', record })}>
        <ShieldCheck />Recheck standby {seat}
      </Button>}
      <Button variant={record ? 'destructive' : 'outline'} size="sm" disabled={blocked} onClick={() => setOpen(true)}>
        {request && action.isPending ? <Spinner /> : record ? <Square /> : <Play />}
        {record ? retry ? 'Retry standby ' + seat + ' shutdown' : 'Stop standby ' + seat : 'Start standby ' + seat}
      </Button>
    </div>
    {request && action.isSuccess && action.data && action.data.id === record?.id && record.state === 'running' && remaining > 0 &&
      <p role="status" className={hint}>Streaming verified at {new Date(action.data.checked).toLocaleTimeString()}.</p>}
    {request?.kind === 'stop' && action.isSuccess && !record &&
      <p role="status" className={hint}>Standby {seat} stopped. The volumes were preserved.</p>}
    {request && action.isError && <Alert variant="destructive">
      <AlertTitle>{request.kind === 'start' ? 'Standby startup could not be confirmed' :
        request.kind === 'stop' ? 'Standby shutdown could not be confirmed' : 'Standby check failed'}</AlertTitle>
      <AlertDescription>{(action.error instanceof APIError && Object.hasOwn(advice, action.error.code) && advice[action.error.code]) ||
        'Refresh standby status and check the original Agent. Preserve both volumes.'}</AlertDescription>
    </Alert>}
    <AlertDialog open={open} onOpenChange={setOpen}>
      <AlertDialogContent className="max-h-[90dvh] overflow-y-auto [overflow-wrap:anywhere]">
        <AlertDialogHeader>
          <AlertDialogTitle>{record ? 'Stop' : 'Start'} standby {seat}?</AlertDialogTitle>
          <AlertDialogDescription>
            {record ? <>Stop replication on <strong>{node}</strong> and keep both volumes.
              {strict && ' Stopping the last synchronous standby can block writes on the primary.'}</> :
              <>The first start copies the database from <strong>{run.members[0].nodeId}</strong> to dedicated persistent volumes on <strong>{node}</strong>.
                The Agent receives the database credentials and encryption key over mutual TLS. Automatic promotion stays disabled.</>}
          </AlertDialogDescription>
        </AlertDialogHeader>
        <AlertDialogFooter>
          <AlertDialogCancel>Cancel</AlertDialogCancel>
          <AlertDialogAction disabled={blocked} variant="destructive" onClick={() => {
            setOpen(false)
            action.mutate(record ? { ...inputs, kind: 'stop', record } : { ...inputs, kind: 'start' })
          }}>
            Confirm standby {seat} {record ? 'shutdown' : 'startup'}
          </AlertDialogAction>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>
  </section>
}
