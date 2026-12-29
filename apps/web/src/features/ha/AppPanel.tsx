import { LoginTrends } from '../authentication/LoginTrends'
import { SocialProviders } from '../authentication/SocialProviders'
import { extraServices, serviceLabels, type Inventory } from './types'
import { ScaleBatch } from './ScaleBatch'
import { useIsMutating, useQueryClient } from '@tanstack/react-query'
import { AppLogSummary } from './AppLogSummary'
import { Play, RefreshCw, ShieldCheck, Square } from 'lucide-react'
import { useEffect, useRef, useState } from 'react'
import { downloadJSON } from './PlanDetails'
import { GatewayRoutes } from './GatewayRoutes'
import { APIError, apiFetch } from '@/api/client'
import { Alert, AlertDescription, AlertTitle } from '@/components/ui/alert'
import {
  AlertDialog, AlertDialogAction, AlertDialogCancel, AlertDialogContent, AlertDialogDescription,
  AlertDialogFooter, AlertDialogHeader, AlertDialogTitle,
} from '@/components/ui/alert-dialog'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Spinner } from '@/components/ui/spinner'
import type { HADCS, HAPrimary, HAServer, HAApp, HAGateway } from './types'
import { startMargin } from './useDCS'
import { matchesStandby, type useStandbys } from './useStandbys'
import { matchesGateway, matchesSnapshot, matchesWriter, matchesApp, writerSeats } from './useWriters'

const hint = 'text-[13px] leading-5 text-muted-foreground'
const labels = { starting: 'Starting', running: 'Running', stopping: 'Shutdown pending', stopped: 'Stopped' }
const advice: Record<string, string> = {
  HA_APP_UNSUPPORTED: 'Check the runtime Agent and its PostgREST and Functions images on this node.',
  HA_APP_FAILED: 'Check the private network and enable --ha-apps on each application node.',
  HA_APP_CHANGED: 'Check the active database leader and the application containers on the original node.',
  HA_APP_CLEANUP_PENDING: 'Restore the original Agent and retry application shutdown.',
  HA_APP_CONFLICT: 'Refresh roles and check all proxies and the server plan.',
}

type Props = {
  server: HAServer; primary: HAPrimary; run: HADCS; standbys: ReturnType<typeof useStandbys>
  disabled: boolean; stable: boolean; expiresAt: string; now: number
}

export function AppPanel(props: Props) {
  const { primary, server, run, standbys, disabled, expiresAt, now, stable } = props
  const { list, action } = standbys.apps
  const records = list.data?.filter(w => w.serverId === server.id || w.primaryId === primary.id)
  const gateways = standbys.gateways
  const gatewayRows = gateways.list.data?.filter(g => g.primaryId === primary.id || g.serverId === server.id) ?? []
  const [confirmBatch, setConfirmBatch] = useState('')
  const targets = server.members.filter(m => [m.replicas.postgrest, m.replicas.functions].every(n => Number.isInteger(n) && n > 0 && n <= 100))
  const batch = targets.map(m => m.seat).sort().join('')
  const [showSocial, setShowSocial] = useState(false)
  const [refresh, setRefresh] = useState(0)
  const writers = standbys.writers
  const planned = writerSeats(server)
  const ready = primary.state === 'running' && writers.list.isSuccess && planned.length >= 2 &&
    planned.every(m => writers.list.data?.some(w => w.seat === m.seat && w.state === 'running' && matchesWriter(w, primary, run, server))) &&
    standbys.list.isSuccess && run.members.filter(m => m.seat !== 'A').every(m =>
      standbys.list.data?.some(s => s.seat === m.seat && s.state === 'running' && matchesStandby(s, primary, run)))
  const busy = useIsMutating({ mutationKey: ['ha-scale', server.id] }) > 0 || gateways.action.isPending || gateways.list.isFetching || action.isPending || list.isFetching || writers.action.isPending || writers.list.isFetching
  const batchBlocked = disabled || busy || !stable || !ready || standbys.list.isFetching || !gateways.list.isSuccess ||
    !!gatewayRows.length || !records || records.some(a => a.state !== 'running') || !(Date.parse(expiresAt) > now + startMargin)
  const batchRequest = action.variables?.primary.id === primary.id && action.variables.kind === 'start' && action.variables.batch
  const invalid = list.isError || records?.some(w => !matchesApp(w, primary, run, server))
  if (list.data === null || (!invalid && !ready && !records?.length && !gatewayRows.length)) return null
  return <section aria-label="Private applications" className="min-w-0 space-y-3 border-t pt-3">
    <div className="flex flex-wrap items-center justify-between gap-2">
      <h5 className="font-medium">Private applications</h5>
      <Button variant="ghost" size="sm" disabled={busy || disabled}
        onClick={() => { action.reset(); gateways.action.reset(); setRefresh(r => r + 1); void gateways.list.refetch(); void list.refetch() }}>
        <RefreshCw className={list.isFetching ? 'animate-spin' : ''} />Refresh apps
      </Button>
    </div>
    {list.isPending ? <p className={hint} role="status">Checking applications…</p> :
      invalid ? <Alert variant="destructive">
        <AlertTitle>Cannot confirm private applications</AlertTitle>
        <AlertDescription>Refresh apps and check replica counts against the server plan.</AlertDescription>
      </Alert> : <>
        <p className={hint}>Private network only. Edge loads the selected function versions at startup. New deployments with selected functions require a valid JWT.
          {records?.length ? ' Stop all apps before removing a writer proxy.' : ''}</p>
        {batch.length >= 2 && <>
          <Button variant="outline" size="sm" disabled={batchBlocked} onClick={() => setConfirmBatch(server.id + batch)}>
            <Play />Start or verify apps {batch}
          </Button>
          <AlertDialog open={confirmBatch === server.id + batch} onOpenChange={open => { if (!open) setConfirmBatch('') }}>
            <AlertDialogContent>
              <AlertDialogHeader>
                <AlertDialogTitle>Deploy private apps to {batch}?</AlertDialogTitle>
                <AlertDialogDescription>Check running apps and start missing replicas on {targets.map(m => m.nodeId).join(', ')}.
                  If a seat fails, earlier seats stay running. No gateway will change.</AlertDialogDescription>
              </AlertDialogHeader>
              <AlertDialogFooter>
                <AlertDialogCancel>Cancel</AlertDialogCancel>
                <AlertDialogAction disabled={batchBlocked} onClick={() => action.mutate({ kind: 'start', server, primary, run, expiresAt,
                  seat: batch[0] as HAApp['seat'], batch })}>Confirm batch startup</AlertDialogAction>
              </AlertDialogFooter>
            </AlertDialogContent>
          </AlertDialog>
          {batchRequest && <p role="status" className={hint}>{action.isPending ? 'Checking and starting application seats…' :
            action.isSuccess ? 'Application seats verified.' : 'Batch incomplete. Refresh apps and check each seat before retrying.'}</p>}
        </>}
        {!invalid && records?.some(a => a.authApi && a.state === 'running') && gatewayRows.some(g => g.state === 'running') && <>
          <Button type="button" variant="outline" disabled={disabled || busy} aria-expanded={showSocial} onClick={() => setShowSocial(value => !value)}>Social login</Button>
          {showSocial && <fieldset disabled={disabled || busy} className="min-w-0 rounded-lg border p-4">
            <p className="mb-3 text-sm">Manual linking · {records.filter(a => a.authApi && a.state === 'running').every(a => a.authManualLinking) ? 'Enabled on all active Auth seats' : 'Not enabled on all active Auth seats'}</p>
            <LoginTrends ha project={server.id} />
            <SocialProviders key={server.id} ha projectId={server.id} />
          </fieldset>}
        </>}
        {!!records?.length && <AppLogSummary key={[refresh, ...records.map(a => a.id + a.state)].join()} apps={records} disabled={disabled || busy} />}
        <ManagedGateway key={[primary.id, refresh, ...(records ?? []).map(a => a.id)].join()} {...props}
          rows={gatewayRows} apps={records ?? []} disabled={disabled || busy}
          stable={stable && ready && !standbys.list.isFetching} />
        {ready && stable && !disabled && !busy && !standbys.list.isFetching && !!records?.length &&
          records.every(a => a.state === 'running') &&
          <GatewayDownload key={primary.id + records.map(a => a.id).join()} primaryId={primary.id} apps={records} />}
        {(!ready || !stable) && <p className={hint}>Confirm database roles and all writer proxies before starting or checking apps.</p>}
        {Date.parse(expiresAt) <= now + startMargin && <p className={hint}>Starting apps requires more than 10 minutes of certificate validity.</p>}
        <div className="grid min-w-0 gap-3 lg:grid-cols-3">
          {server.members.map(({ seat, nodeId, replicas }) => {
            const record = records?.find(w => w.seat === seat)
            const supported = [replicas.postgrest, replicas.functions].every(n => Number.isInteger(n) && n > 0 && n <= 100)
            return <AppSeat key={[server.id, seat, replicas.postgrest, replicas.functions, record?.id].join()} {...props} disabled={disabled || busy || !supported}
              stable={stable && ready && !standbys.list.isFetching} seat={seat} nodeId={nodeId} record={record} replicas={replicas} />
          })}
        </div>
      </>}
  </section>
}

function AppSeat({ server, primary, run, standbys, disabled, stable, expiresAt, now, seat, nodeId, replicas, record }:
  Props & { seat: HAApp['seat']; nodeId: string; replicas: Record<string, number>; record?: HAApp }) {
  const [open, setOpen] = useState(false)
  const { action } = standbys.apps
  const request = action.variables?.primary.id === primary.id && action.variables.seat === seat && !(action.variables.kind === 'start' && action.variables.batch) ? action.variables : undefined
  const retry = record?.state === 'stopping' || (request?.kind === 'stop' && request.record.id === record?.id && action.isError)
  const inputs = { server, primary, run, seat, expiresAt }
  const inventory = useQueryClient().getQueryData<Inventory>(['ha-preflight', 'inventory'])
  const counts = extraServices.map(k => [serviceLabels[k], record ? record[k] : inventory?.appServices?.includes(k) && replicas[k]])
  const [rest, setRest] = useState(replicas.postgrest)
  const [functions, setFunctions] = useState(replicas.functions)
  const custom = rest !== replicas.postgrest || functions !== replicas.functions
  const endpoint = ['PostgREST × ' + (record?.rest ?? rest), 'Functions × ' + (record?.functions ?? functions),
    ...counts.filter(([, n]) => n).map(([service, n]) => service + ' × ' + n)].join(' · ')
  const remaining = Date.parse(expiresAt) - now
  const gateways = standbys.gateways
  const pinned = !gateways.list.isSuccess || gateways.list.data?.some(g => (g.serverId === server.id || g.primaryId === primary.id) && (!g.localOnly || g.seat === seat))
  const blocked = disabled || !!pinned || (!record && (!stable || remaining <= startMargin))
  return <section aria-label={'Applications ' + seat} className="min-w-0 space-y-2 rounded-md bg-muted/40 p-3 [overflow-wrap:anywhere]">
    <div className="flex flex-wrap items-center justify-between gap-2">
      <p className="font-medium">Apps {seat} · {nodeId}</p>
      <Badge variant={retry ? 'destructive' : 'secondary'}>{record ? labels[record.state] : 'Inactive'}</Badge>
    </div>
    <code className="text-xs">{endpoint}</code>
    {!record && <div className="space-y-1">
      {([['PostgREST', replicas.postgrest, rest, setRest], ['Functions', replicas.functions, functions, setFunctions]] as const)
        .map(([label, max, value, update]) => Number.isInteger(max) && max > 1 && max <= 100 &&
          <label key={label} className="flex items-center justify-between gap-2 text-sm">
            {label} replicas {seat}
            <select className="rounded border bg-background p-1" disabled={blocked} value={value}
              onChange={event => update(Number(event.currentTarget.value))}>
              {Array.from({ length: max }, (_, i) => <option key={i} value={i + 1}>{i + 1}</option>)}
            </select>
          </label>)}
      {custom && <p className={hint}>This selection applies to individual startup only. Batch startup uses the server plan.</p>}
    </div>}
    {record?.state === 'running' && <p className={hint}>{record.requireJwt ? 'Functions require a signed JWT.' : 'Health only or legacy runtime without JWT checks.'}</p>}
    <div className="flex flex-wrap gap-2">
      {record?.state === 'running' && <Button variant="outline" size="sm"
        disabled={disabled || !stable || remaining <= 0}
        onClick={() => action.mutate({ ...inputs, kind: 'verify', record })}>
        <ShieldCheck />Recheck apps {seat}
      </Button>}
      <Button variant={record ? 'destructive' : 'outline'} size="sm" disabled={blocked} onClick={() => setOpen(true)}>
        {request && action.isPending ? <Spinner /> : record ? <Square /> : <Play />}
        {record ? retry ? 'Retry apps ' + seat + ' shutdown' : 'Stop apps ' + seat : 'Start apps ' + seat}
      </Button>
    </div>
    {request && action.isSuccess && action.data && action.data.id === record?.id && record.state === 'running' && stable && remaining > 0 &&
      <p role="status" className={hint}>Apps verified at {new Date(action.data.checked).toLocaleTimeString()}.</p>}
    {request?.kind === 'stop' && action.isSuccess && !record && <p role="status" className={hint}>Apps {seat} stopped.</p>}
    {request && action.isError && <Alert variant="destructive">
      <AlertTitle>{request.kind === 'start' ? 'Apps startup could not be confirmed' :
        request.kind === 'stop' ? 'Apps shutdown could not be confirmed' : 'Apps check failed'}</AlertTitle>
      <AlertDescription>{(action.error instanceof APIError && Object.hasOwn(advice, action.error.code) && advice[action.error.code]) ||
        'Refresh apps status and check the original Agent.'}</AlertDescription>
    </Alert>}
    <AlertDialog open={open} onOpenChange={setOpen}>
      <AlertDialogContent className="max-h-[90dvh] overflow-y-auto [overflow-wrap:anywhere]">
        <AlertDialogHeader>
          <AlertDialogTitle>{record ? 'Stop' : 'Start'} apps {seat}?</AlertDialogTitle>
          <AlertDialogDescription>
            {record ? <>Stopping <strong>{endpoint}</strong> on {nodeId} will interrupt requests.</> :
              <>Start <strong>{endpoint}</strong> on {nodeId} inside the private lab network.</>}
          </AlertDialogDescription>
        </AlertDialogHeader>
        <AlertDialogFooter>
          <AlertDialogCancel>Cancel</AlertDialogCancel>
          <AlertDialogAction disabled={blocked} variant="destructive" onClick={() => {
            setOpen(false)
            action.mutate(record ? { ...inputs, kind: 'stop', record } : { ...inputs, kind: 'start', replicas: custom ? { rest, functions } : undefined })
          }}>
            Confirm apps {seat} {record ? 'shutdown' : 'startup'}
          </AlertDialogAction>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>
  </section>
}

function GatewayDownload({ primaryId, apps }: { primaryId: string; apps: HAApp[] }) {
  const [status, setStatus] = useState<'idle' | 'checking' | 'failed'>('idle')
  const pending = useRef<AbortController | null>(null)
  useEffect(() => () => pending.current?.abort(), [])
  const download = async () => {
    pending.current?.abort()
    const controller = new AbortController()
    pending.current = controller
    setStatus('checking')
    try {
      const result = await apiFetch<{ primaryId: string; appIds: string[]; config: { static_resources: object } }>(
        '/api/ha/primaries/' + primaryId + '/app-gateway', { method: 'POST', signal: controller.signal })
      const expected = apps.map(a => a.id).sort()
      if (result.primaryId !== primaryId || !Array.isArray(result.appIds) || result.appIds.length !== expected.length ||
        result.appIds.sort().some((id, i) => id !== expected[i]) || !result.config?.static_resources) {
        throw new Error('Changed gateway')
      }
      if (controller.signal.aborted) return
      downloadJSON({ static_resources: result.config.static_resources }, 'private-envoy-' + primaryId + '.json')
      setStatus('idle')
    } catch {
      if (!controller.signal.aborted) setStatus('failed')
    }
  }
  return <div className="space-y-1">
    <Button size="sm" variant="outline" disabled={status === 'checking'} onClick={() => void download()}>
      {status === 'checking' ? 'Checking private routes…' : 'Download private Envoy config'}
    </Button>
    <p className={hint}>Snapshot of running seats only. Keep port 8080 private. Download again after replica changes.</p>
    {status === 'failed' && <p role="alert">Cannot confirm gateway routes. Refresh apps and retry.</p>}
  </div>
}

type GatewayProps = Props & { apps: HAApp[]; rows: HAGateway[] }
type GatewayNotice = { kind: 'start' | 'verify' | 'stop'; id?: string; failed?: boolean; checked?: number }

function ManagedGateway(props: GatewayProps) {
  const { primary, server, run, standbys, apps, rows } = props
  const { list } = standbys.gateways
  if (list.isSuccess && list.data === null) return null
  if (list.isPending) return <p className={hint} role="status">Checking gateway status…</p>
  if (list.isError || rows.some(row => !matchesGateway(row, primary, run, server))) return <Alert variant="destructive">
    <AlertTitle>Cannot confirm the managed gateway</AlertTitle>
    <AlertDescription>Refresh apps before changing replica placement.</AlertDescription>
  </Alert>
  if (!apps.length && !rows.length) return null
  const legacy = rows.some(row => !row.perSeat)
  const changed = rows.some(row => !matchesSnapshot(row, apps))
  return <section aria-label="Managed gateway" className="space-y-2 rounded-md border p-3 [overflow-wrap:anywhere]">
    <h6 className="font-medium">Private HTTP gateways</h6>
    <p className={hint}><code>managed-gateway:8080</code> routes REST and Functions requests inside the lab network.
      {rows.length > 0 && (rows[0].localOnly ? ' Each gateway serves only its own seat. Move traffic away and stop that gateway before updating its apps.' : ' Stop all gateways before starting or stopping apps.')}
      {legacy && ' Stop the legacy gateway before adding gateways on other seats.'}</p>
    {rows.length > 0 && rows.every(g => g.localOnly) &&
      <ScaleBatch key={primary.id} server={server} gateways={rows}
        disabled={props.disabled || !props.stable || changed || !(Date.parse(props.expiresAt) > props.now + startMargin)} />}
    {changed && <p role="alert">Gateway routes differ from the current apps. Refresh apps before rechecking.</p>}
    {!changed && rows.length >= 2 && rows.every(row => row.perSeat && row.state === 'running') &&
      <GatewayRoutes key={rows.map(row => row.id).sort().join()} primaryId={primary.id} gateways={rows}
        disabled={props.disabled || !props.stable || Date.parse(props.expiresAt) <= props.now} />}
    {server.members.map(({ seat, nodeId }) => {
      const record = rows.find(row => row.seat === seat)
      if (!record && (legacy || !apps.some(app => app.seat === seat && app.state === 'running'))) return null
      return <GatewaySeat key={seat} {...props} seat={seat} nodeId={nodeId} record={record} changed={changed} />
    })}
  </section>
}

function GatewaySeat({ primary, server, run, standbys, expiresAt, now, stable, disabled, apps, rows, record, seat, nodeId, changed }:
  GatewayProps & { record?: HAGateway; seat: HAApp['seat']; nodeId: string; changed: boolean }) {
  const [confirm, setConfirm] = useState<string>()
  const [notice, setNotice] = useState<GatewayNotice>()
  const { action } = standbys.gateways
  const remaining = Date.parse(expiresAt) - now
  const localOnly = rows[0]?.localOnly ?? confirm === 'local'
  const targets = localOnly ? apps.filter(a => a.seat === seat) : apps
  const eligible = stable && !changed && targets.length > 0 && targets.every(a => a.state === 'running')
  const visible = notice && (!notice.id || notice.id === record?.id || (notice.kind === 'stop' && !record)) ? notice : undefined
  const retry = record?.state === 'stopping' || (visible?.kind === 'stop' && visible.failed)
  const blocked = disabled || (!record && (!eligible || remaining <= startMargin))
  const inputs = { primary, server, run, expiresAt, apps, seat }
  const legacy = record && !record.perSeat
  const suffix = legacy ? '' : ' ' + seat
  const target = record?.id ?? (localOnly ? 'local' : 'start')
  const execute = async (request: { kind: 'start'; localOnly: boolean } | { kind: 'verify' | 'stop'; record: HAGateway }) => {
    const { kind } = request
    setConfirm(undefined)
    setNotice(undefined)
    try {
      const result = await action.mutateAsync({ ...inputs, ...request })
      setNotice({ kind, id: result?.id ?? record?.id, checked: result?.checked })
    } catch {
      setNotice({ kind, failed: true, id: record?.id })
    }
  }
  return <div className="space-y-2 border-t pt-2" role="group" aria-label={'Gateway ' + seat}>
    <div className="flex flex-wrap items-center justify-between gap-2">
      <div>
        <p className="text-sm font-medium">Seat {seat} · {nodeId}</p>
        {record?.perSeat && <code className={hint}>managed-gateway-{seat.toLowerCase()}:8080</code>}
      </div>
      <Badge variant={retry ? 'destructive' : 'secondary'}>{record ? labels[record.state] : 'Inactive'}</Badge>
    </div>
    <div className="flex flex-wrap gap-2">
      {record ? <>
        {record.state === 'running' && <Button variant="outline" size="sm" disabled={disabled || !eligible || remaining <= 0}
          onClick={() => void execute({ kind: 'verify', record })}>
          <ShieldCheck />Recheck gateway{suffix}
        </Button>}
        <Button variant="destructive" size="sm" disabled={blocked} onClick={() => setConfirm(target)}>
          <Square />{retry ? 'Retry gateway shutdown' : 'Stop gateway'}{suffix}
        </Button>
      </> : <>
      <Button variant="outline" size="sm" disabled={blocked} onClick={() => setConfirm(target)}>
        <Play />{localOnly ? 'Start local gateway on ' : 'Start gateway on '}{seat}
      </Button>
      {!rows.length && <Button variant="outline" size="sm" disabled={blocked} onClick={() => setConfirm('local')}>
        Start seat-only gateway on {seat}
      </Button>}
      </>}
    </div>
    {visible?.checked && record?.state === 'running' && eligible && remaining > 0 &&
      <p role="status" className={hint}>Gateway verified at {new Date(visible.checked).toLocaleTimeString()}.</p>}
    {visible?.kind === 'stop' && !visible.failed && !record && <p role="status" className={hint}>Gateway stopped.</p>}
    {visible?.failed && <Alert variant="destructive">
      <AlertTitle>Gateway {visible.kind === 'stop' ? 'shutdown' : visible.kind === 'start' ? 'startup' : 'check'} could not be confirmed</AlertTitle>
      <AlertDescription>{visible.kind === 'stop' ? 'Wait for active connections to finish. Check the original Agent, then retry shutdown.' :
        'Refresh apps and check the Agent, Envoy image and private routes.'}</AlertDescription>
    </Alert>}
    <AlertDialog open={confirm === target} onOpenChange={value => { if (!value) setConfirm(undefined) }}>
      <AlertDialogContent>
        <AlertDialogHeader>
          <AlertDialogTitle>{record ? 'Stop' : 'Start'} gateway on {seat}?</AlertDialogTitle>
          <AlertDialogDescription>
            {record ? (rows.some(row => row.seat !== seat && row.state === 'running')
              ? 'Connections to this gateway may be interrupted. Other gateways will remain in place.'
              : 'Stopping the last gateway will interrupt private HTTP requests.') :
              localOnly ? 'Route only to applications on seat ' + seat + '. Use a second seat-only gateway and an upstream traffic switch for maintenance.' :
              'Start Envoy on ' + nodeId + ' and route requests to seats ' + apps.map(a => a.seat).join(', ') + '.'}
            {record && ' New gateways stop accepting connections and wait up to 40 seconds per attempt. Older gateways may disconnect clients immediately.'}
          </AlertDialogDescription>
        </AlertDialogHeader>
        <AlertDialogFooter>
          <AlertDialogCancel>Cancel</AlertDialogCancel>
          <AlertDialogAction disabled={blocked} variant="destructive" onClick={() => void execute(record ? { kind: 'stop', record } : { kind: 'start', localOnly })}>
            Confirm gateway {record ? 'shutdown' : 'startup'}
          </AlertDialogAction>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>
  </div>
}
