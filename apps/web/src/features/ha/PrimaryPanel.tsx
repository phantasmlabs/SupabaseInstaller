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
import { matchesSwitch } from './useSwitches'
import { AppPanel } from './AppPanel'
import { WriterPanel } from './WriterPanel'
import { SwitchPanel } from './SwitchPanel'
import { StandbyPanel } from './StandbyPanel'
import type { useStandbys } from './useStandbys'
import type { HADCS, HASeed, HAServer } from './types'
import { startMargin } from './useDCS'
import { matchesPrimary, type usePrimaries } from './usePrimaries'

const hint = 'text-[13px] leading-5 text-muted-foreground'
const advice: Record<string, string> = {
  HA_PRIMARY_FAILED: 'Check the original database volumes, Patroni image and etcd quorum before retrying.',
  HA_PRIMARY_UNSUPPORTED: 'Update the Agent and check the Patroni image on seat A.',
  HA_PRIMARY_CHANGED: 'Check that the original database is still the Patroni leader on seat A.',
  HA_PRIMARY_CLEANUP_PENDING: 'Restore the original Agent and retry shutdown before stopping etcd.',
  HA_PRIMARY_CONFLICT: 'Refresh etcd, initialization and Patroni records before retrying.',
  HA_SERVER_KEYS_UNAVAILABLE: 'Check the Manager master key before retrying.',
}
const labels = { starting: 'Starting', running: 'Primary running', stopping: 'Shutdown pending', stopped: 'Stopped' }

export function PrimaryPanel({ server, primaries, standbys, seed, run, disabled, strict, expiresAt, now }: {
  server: HAServer; standbys: ReturnType<typeof useStandbys>; primaries: ReturnType<typeof usePrimaries>; seed?: HASeed; run: HADCS
  disabled: boolean; strict: boolean; expiresAt: string; now: number
}) {
  const [open, setOpen] = useState(false)
  const { list, action } = primaries
  const primary = list.data?.find(p => p.serverId === run.serverId)
  const request = action.variables?.run.id === run.id ? action.variables : undefined
  const retry = primary?.state === 'stopping' || (request?.kind === 'stop' && request.primary.id === primary?.id && action.isError)
  const remaining = Date.parse(expiresAt) - now
  const switches = standbys.switches
  const record = primary && switches.list.data?.find(s => s.serverId === primary.serverId || s.primaryId === primary.id)
  const uncertain = primary && switches.action.variables?.primary.id === primary.id && !record &&
    (switches.action.isError || switches.action.data?.state === 'active')
  const fixed = !primary || (switches.list.isSuccess && !record && !switches.action.isPending && !uncertain)
  const locked = disabled || list.isFetching || action.isPending || switches.action.isPending || switches.list.isFetching
  const replicas = standbys.list.data?.filter(s => s.serverId === run.serverId)
  const writers = standbys.writers
  const apps = standbys.apps
  const pinned = !apps.list.isSuccess || apps.list.isFetching || apps.action.isPending ||
    apps.list.data?.some(a => a.serverId === run.serverId || a.primaryId === primary?.id) || !writers.list.isSuccess || writers.list.isFetching || writers.action.isPending ||
    writers.list.data?.some(w => w.serverId === run.serverId || w.primaryId === primary?.id)
  const blocked = locked || (primary
    ? pinned || !standbys.list.isSuccess || standbys.list.isFetching || !!replicas?.length
    : remaining <= startMargin)
  const warning = strict ? 'Strict synchronous replication may block writes until a standby joins.' : ''
  const inputs = seed && { seed, run, expiresAt }
  if (!primary && !list.isError && !inputs) return null

  return <section aria-label="Patroni primary" className="min-w-0 space-y-3 border-t pt-3">
    <div className="flex flex-wrap items-center justify-between gap-2">
      <div className="flex flex-wrap items-center gap-2">
        <h5 className="font-medium">Patroni{fixed && ' · Seat A'}</h5>
        {fixed && primary && list.isSuccess && matchesPrimary(primary, run, seed) &&
          <Badge variant={retry ? 'destructive' : 'secondary'}>{labels[primary.state]}</Badge>}
      </div>
      <Button variant="ghost" size="sm" disabled={list.isFetching || action.isPending}
        onClick={() => { action.reset(); void list.refetch() }}>
        <RefreshCw className={list.isFetching ? 'animate-spin' : ''} />Refresh Patroni
      </Button>
    </div>
    {list.isPending ? <p role="status" className={hint}>Checking Patroni status…</p> :
      list.isError || !inputs || (primary && !matchesPrimary(primary, run, seed)) ? <Alert variant="destructive">
        <AlertTitle>Cannot confirm Patroni status</AlertTitle>
        <AlertDescription>Refresh etcd, initialization and Patroni records before proceeding.</AlertDescription>
      </Alert> : list.data === null ? <p className={hint}>This Manager does not support Patroni startup.</p> : <>
        {primary && <SwitchPanel key={record ? [record.id, record.leader, record.target, record.updatedAt].join('-') : 'default'}
          primary={primary} run={run} standbys={standbys} disabled={locked} expiresAt={expiresAt} now={now} record={record} uncertain={!!uncertain} />}
        {primary && <WriterPanel server={server} primary={primary} run={run} standbys={standbys}
          disabled={locked} expiresAt={expiresAt} now={now} stable={!!fixed || (!uncertain && record?.state === 'active' &&
            switches.list.isSuccess && matchesSwitch(record, primary))} />}
        {primary && <AppPanel server={server} primary={primary} run={run} standbys={standbys}
          disabled={locked} expiresAt={expiresAt} now={now} stable={!!fixed || (!uncertain && record?.state === 'active' &&
            switches.list.isSuccess && matchesSwitch(record, primary))} />}
        {fixed && <>
          <p className={hint}>Patroni manages PostgreSQL on <strong>{run.members[0].nodeId}</strong>.
            No application ports are published. {warning}</p>
          {primary ? <p className={hint}>Stop Patroni before checking offline volumes or stopping etcd.</p> :
            remaining <= startMargin && <p className={hint}>Patroni requires more than 10 minutes of certificate validity to start.</p>}
          <div className="flex flex-wrap gap-2">
            {primary?.state === 'running' && <Button variant="outline" size="sm" disabled={locked || remaining <= 0}
              onClick={() => action.mutate({ ...inputs, kind: 'verify', primary })}>
              <ShieldCheck />Recheck Patroni
            </Button>}
            <Button variant={primary ? 'destructive' : 'outline'} size="sm" disabled={blocked} onClick={() => setOpen(true)}>
              {request && action.isPending ? <Spinner /> : primary ? <Square /> : <Play />}
              {primary ? retry ? 'Retry Patroni shutdown' : 'Stop Patroni' : 'Start Patroni'}
            </Button>
          </div>
          {request && action.isSuccess && action.data && action.data.id === primary?.id && primary.state === 'running' && remaining > 0 &&
            <p role="status" className={hint}>Primary verified at {new Date(action.data.checked).toLocaleTimeString()}.</p>}
          {request?.kind === 'stop' && action.isSuccess && !primary &&
            <p role="status" className={hint}>Patroni stopped. The database volumes were preserved.</p>}
          {request && action.isError && <Alert variant="destructive">
            <AlertTitle>{request.kind === 'start' ? 'Patroni startup could not be confirmed' :
              request.kind === 'stop' ? 'Patroni shutdown could not be confirmed' : 'Primary check failed'}</AlertTitle>
            <AlertDescription>{(action.error instanceof APIError && Object.hasOwn(advice, action.error.code) && advice[action.error.code]) ||
              'Refresh Patroni and check the Agent on seat A. Preserve the data and configuration volumes.'}</AlertDescription>
          </Alert>}
          {primary && <StandbyPanel primary={primary} run={run} standbys={standbys}
            disabled={locked} pinned={!!pinned} strict={strict} expiresAt={expiresAt} now={now} />}
          <AlertDialog open={open} onOpenChange={setOpen}>
            <AlertDialogContent className="max-h-[90dvh] overflow-y-auto [overflow-wrap:anywhere]">
              <AlertDialogHeader>
                <AlertDialogTitle>{primary ? 'Stop Patroni on seat A?' : 'Start Patroni on seat A?'}</AlertDialogTitle>
                <AlertDialogDescription>
                  {primary ? <>Shut down PostgreSQL on <strong>{run.members[0].nodeId}</strong>. The existing volumes and etcd members will remain in place.</> :
                    <>Start PostgreSQL on <strong>{run.members[0].nodeId}</strong> using the initialized volumes.
                      No standby will be cloned and no application port will be published. {warning}</>}
                </AlertDialogDescription>
              </AlertDialogHeader>
              <AlertDialogFooter>
                <AlertDialogCancel>Cancel</AlertDialogCancel>
                <AlertDialogAction disabled={blocked} variant="destructive" onClick={() => {
                  setOpen(false)
                  action.mutate(primary ? { ...inputs, kind: 'stop', primary } : { ...inputs, kind: 'start' })
                }}>
                  {primary ? 'Confirm Patroni shutdown' : 'Confirm Patroni startup'}
                </AlertDialogAction>
              </AlertDialogFooter>
            </AlertDialogContent>
          </AlertDialog>
        </>}
      </>}
  </section>
}
