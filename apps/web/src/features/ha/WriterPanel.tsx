import { Play, RefreshCw, ShieldCheck, Square } from 'lucide-react'
import { useState } from 'react'
import { useMutation } from '@tanstack/react-query'
import { APIError, apiFetch } from '@/api/client'
import { Alert, AlertDescription, AlertTitle } from '@/components/ui/alert'
import {
  AlertDialog, AlertDialogAction, AlertDialogCancel, AlertDialogContent, AlertDialogDescription,
  AlertDialogFooter, AlertDialogHeader, AlertDialogTitle,
} from '@/components/ui/alert-dialog'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Spinner } from '@/components/ui/spinner'
import type { HADCS, HAPrimary, HAServer, HAWriter } from './types'
import { startMargin } from './useDCS'
import { matchesStandby, type useStandbys } from './useStandbys'
import { matchesWriter, writerSeats } from './useWriters'

const hint = 'text-[13px] leading-5 text-muted-foreground'
const labels = { starting: 'Starting', running: 'Running', stopping: 'Shutdown pending', stopped: 'Stopped' }
const advice: Record<string, string> = {
  HA_WRITER_UNSUPPORTED: 'Check the runtime Agent and its Envoy image on this node.',
  HA_WRITER_FAILED: 'Check the private network and ensure all three Agents had writer support enabled before Patroni started.',
  HA_WRITER_CHANGED: 'Check the active database leader and the proxy on the original node.',
  HA_WRITER_CLEANUP_PENDING: 'Restore the original Agent and retry proxy shutdown.',
  HA_WRITER_CONFLICT: 'Refresh roles and check both standbys and the server plan.',
}

type Props = {
  server: HAServer; primary: HAPrimary; run: HADCS; standbys: ReturnType<typeof useStandbys>
  disabled: boolean; stable: boolean; expiresAt: string; now: number
}

export function WriterPanel(props: Props) {
  const { primary, server, run, standbys, disabled, expiresAt, now, stable } = props
  const { list, action } = standbys.writers
  const records = list.data?.filter(w => w.serverId === server.id || w.primaryId === primary.id)
  const replicas = standbys.list.data?.filter(s => s.serverId === server.id)
  const ready = primary.state === 'running' && standbys.list.isSuccess && replicas?.length === 2 &&
    replicas.every(s => s.state === 'running' && matchesStandby(s, primary, run))
  const leader = standbys.switches.list.data?.find(s => s.primaryId === primary.id)?.leader ?? 'A'
  const planned = writerSeats(server).map(m => records?.find(w => w.seat === m.seat))
  const busy = action.isPending || list.isFetching
  const invalid = list.isError || records?.some(w => !matchesWriter(w, primary, run, server))
  if (list.data === null || (!invalid && !ready && !records?.length)) return null
  return <section aria-label="Private writer proxies" className="min-w-0 space-y-3 border-t pt-3">
    <div className="flex flex-wrap items-center justify-between gap-2">
      <h5 className="font-medium">Private writer proxies</h5>
      <Button variant="ghost" size="sm" disabled={busy || disabled}
        onClick={() => { action.reset(); void list.refetch() }}>
        <RefreshCw className={list.isFetching ? 'animate-spin' : ''} />Refresh proxies
      </Button>
    </div>
    {list.isPending ? <p className={hint} role="status">Checking proxy status…</p> :
      invalid ? <Alert variant="destructive">
        <AlertTitle>Cannot confirm writer proxies</AlertTitle>
        <AlertDescription>Refresh proxies and check the server plan before stopping any database member.</AlertDescription>
      </Alert> : <>
        <p className={hint}>Envoy routes new connections to the writable database inside the lab network. No host port is published. Enable writer support on all three Agents before starting Patroni.
          {records?.length ? ' Stop every proxy before stopping a standby.' : ''}</p>
        {(!ready || !stable) && <p className={hint}>Confirm all database roles before starting or checking proxies.</p>}
        {Date.parse(expiresAt) <= now + startMargin && <p className={hint}>Starting a proxy requires more than 10 minutes of certificate validity.</p>}
        {stable && ready && !disabled && !busy && Date.parse(expiresAt) > now && planned.length >= 2 &&
          planned.every((w): w is HAWriter => w?.state === 'running') &&
          <RouteCheck key={leader + planned.map(w => w.id).join()} primary={primary} leader={leader} planned={planned} />}
        <div className="grid min-w-0 gap-3 lg:grid-cols-2">
          {writerSeats(server).map(({ seat, nodeId }) => {
            const record = records?.find(w => w.seat === seat)
            return <WriterSeat key={seat + (record?.id ?? '')} {...props} disabled={disabled || busy}
              stable={stable && ready && !standbys.list.isFetching} seat={seat} nodeId={nodeId} record={record} />
          })}
        </div>
      </>}
  </section>
}

function WriterSeat({ server, primary, run, standbys, disabled, stable, expiresAt, now, seat, nodeId, record }:
  Props & { seat: HAWriter['seat']; nodeId: string; record?: HAWriter }) {
  const [open, setOpen] = useState(false)
  const { action } = standbys.writers
  const request = action.variables?.primary.id === primary.id && action.variables.seat === seat ? action.variables : undefined
  const retry = record?.state === 'stopping' || (request?.kind === 'stop' && request.record.id === record?.id && action.isError)
  const inputs = { server, primary, run, seat, expiresAt }
  const endpoint = 'writer-' + seat.toLowerCase() + ':5432'
  const remaining = Date.parse(expiresAt) - now
  const apps = standbys.apps
  const pinned = !apps.list.isSuccess || apps.list.isFetching || apps.action.isPending ||
    apps.list.data?.some(a => a.primaryId === primary.id || a.serverId === server.id)
  const blocked = disabled || (!!record && !!pinned) || (!record && (!stable || remaining <= startMargin))
  return <section aria-label={'Writer proxy ' + seat} className="min-w-0 space-y-2 rounded-md bg-muted/40 p-3 [overflow-wrap:anywhere]">
    <div className="flex flex-wrap items-center justify-between gap-2">
      <p className="font-medium">Seat {seat} · {nodeId}</p>
      <Badge variant={retry ? 'destructive' : 'secondary'}>{record ? labels[record.state] : 'Inactive'}</Badge>
    </div>
    <code className="text-xs">{endpoint}</code>
    <div className="flex flex-wrap gap-2">
      {record?.state === 'running' && <Button variant="outline" size="sm"
        disabled={disabled || !stable || remaining <= 0}
        onClick={() => action.mutate({ ...inputs, kind: 'verify', record })}>
        <ShieldCheck />Recheck proxy {seat}
      </Button>}
      <Button variant={record ? 'destructive' : 'outline'} size="sm" disabled={blocked} onClick={() => setOpen(true)}>
        {request && action.isPending ? <Spinner /> : record ? <Square /> : <Play />}
        {record ? retry ? 'Retry proxy ' + seat + ' shutdown' : 'Stop proxy ' + seat : 'Start proxy ' + seat}
      </Button>
    </div>
    {request && action.isSuccess && action.data && action.data.id === record?.id && record.state === 'running' && stable && remaining > 0 &&
      <p role="status" className={hint}>Proxy verified at {new Date(action.data.checked).toLocaleTimeString()}.</p>}
    {request?.kind === 'stop' && action.isSuccess && !record && <p role="status" className={hint}>Proxy {seat} stopped.</p>}
    {request && action.isError && <Alert variant="destructive">
      <AlertTitle>{request.kind === 'start' ? 'Proxy startup could not be confirmed' :
        request.kind === 'stop' ? 'Proxy shutdown could not be confirmed' : 'Proxy check failed'}</AlertTitle>
      <AlertDescription>{(action.error instanceof APIError && Object.hasOwn(advice, action.error.code) && advice[action.error.code]) ||
        'Refresh proxy status and check the original Agent.'}</AlertDescription>
    </Alert>}
    <AlertDialog open={open} onOpenChange={setOpen}>
      <AlertDialogContent className="max-h-[90dvh] overflow-y-auto [overflow-wrap:anywhere]">
        <AlertDialogHeader>
          <AlertDialogTitle>{record ? 'Stop' : 'Start'} proxy {seat}?</AlertDialogTitle>
          <AlertDialogDescription>
            {record ? <>Stopping <strong>{endpoint}</strong> on {nodeId} will disconnect clients using this proxy.</> :
              <>Start Envoy on {nodeId}. Only clients on the private lab network can reach <strong>{endpoint}</strong>.</>}
          </AlertDialogDescription>
        </AlertDialogHeader>
        <AlertDialogFooter>
          <AlertDialogCancel>Cancel</AlertDialogCancel>
          <AlertDialogAction disabled={blocked} variant="destructive" onClick={() => {
            setOpen(false)
            action.mutate(record ? { ...inputs, kind: 'stop', record } : { ...inputs, kind: 'start' })
          }}>
            Confirm proxy {seat} {record ? 'shutdown' : 'startup'}
          </AlertDialogAction>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>
  </section>
}

type Routes = {
  primaryId: string; serverId: string; systemId: string; seat: string; port: number
  hosts: string[]; ids: string[]; checkedAt: string
}

function RouteCheck({ primary, leader, planned }: { primary: HAPrimary; leader: string; planned: HAWriter[] }) {
  const check = useMutation({
    retry: false, networkMode: 'always',
    mutationFn: async () => {
      const r = await apiFetch<Routes>('/api/ha/primaries/' + primary.id + '/writer-routes', { method: 'POST' })
      const hosts = planned.map(w => 'writer-' + w.seat.toLowerCase())
      if (r.primaryId !== primary.id || r.serverId !== primary.serverId || r.systemId !== primary.systemId ||
        r.seat !== leader || r.port !== 5432 || !Array.isArray(r.hosts) || !Array.isArray(r.ids) ||
        r.hosts.length !== planned.length || r.ids.length !== planned.length || !Number.isFinite(Date.parse(r.checkedAt)) ||
        planned.some((w, i) => w.id !== r.ids[i] || hosts[i] !== r.hosts[i])) throw new Error('Unexpected route receipt.')
      return { hosts: hosts.join(','), time: new Date(r.checkedAt).toLocaleTimeString() }
    },
  })
  return <div className="space-y-2">
    <Button variant="outline" size="sm" disabled={check.isPending} onClick={() => check.mutate()}>
      {check.isPending ? <Spinner /> : <ShieldCheck />}Check all routes
    </Button>
    {check.isError && <p role="alert" className={hint}>Could not verify every route. Refresh roles and recheck each proxy.</p>}
    {check.data && <div role="status" className={hint}>
      <p>All routes verified on seat {leader} at {check.data.time}. For private libpq clients with the cluster CA:</p>
      <code className="break-all">host={check.data.hosts} port=5432 sslmode=verify-full target_session_attrs=read-write</code>
    </div>}
  </div>
}
