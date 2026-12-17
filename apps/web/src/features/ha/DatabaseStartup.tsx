import { shutdownLab } from './shutdownLab'
import { useQueryClient } from '@tanstack/react-query'
import { useEffect, useRef, useState } from 'react'
import { Button } from '@/components/ui/button'
import {
  AlertDialog, AlertDialogAction, AlertDialogCancel, AlertDialogContent, AlertDialogDescription,
  AlertDialogFooter, AlertDialogHeader, AlertDialogTitle,
} from '@/components/ui/alert-dialog'
import { extraServices, serviceLabels, type Inventory, type HAAllocation, type HAServer } from './types'
import { matchesServer, type ServerFiles } from './useServerFiles'
import { matchesInputs, startMargin } from './useDCS'
import { matchesSeed } from './useSeeds'
import { matchesPrimary } from './usePrimaries'
import type { useServers } from './useServers'

import { matchesStandby } from './useStandbys'
import { writerSeats, matchesWriter, matchesApp, matchesGateway, matchesSnapshot } from './useWriters'

type Props = {
  setStarting: (value: boolean) => void
  server: HAServer; item: HAAllocation; servers: ReturnType<typeof useServers>; disabled: boolean
}

export function DatabaseStartup({ server, item, servers, disabled, setStarting }: Props) {
  const inventory = useQueryClient().getQueryData<Inventory>(['ha-preflight', 'inventory'])
  const enabled = extraServices.filter(k => inventory?.appServices?.includes(k))
  const run = servers.dcs.list.data?.find(row => row.serverId === server.id)
  const hold = servers.holds?.[server.id]
  const [maintenance, setMaintenance] = useState<{ key: string; release: boolean }>()
  const cleaning = servers.runtimeCleanups?.[server.id]
  const purging = servers.dataPurges?.[server.id]
  const [deletion, setDeletion] = useState<{ key: string; run: string; id: string; confirm: string }>()
  const workspace = servers.workspaces.list.data?.find(w => w.serverId === server.id)
  const canPurge = !!servers.dataPurges && !run && workspace?.state === 'ready' &&
    [servers.dcs.list, servers.trust.list, servers.workspaces.list, servers.seeds.list].every(
      list => list.isSuccess && list.fetchStatus === 'idle' && Array.isArray(list.data)) &&
    !servers.trust.list.data?.some(t => t.serverId === server.id) &&
    servers.seeds.list.data?.some(s => s.serverId === server.id && s.state === 'initialized' &&
      s.workspaceId === workspace.id && s.manifestSha256 === server.manifestSha256)
  const pending = purging || cleaning || servers.shutdowns?.[server.id]
  const heldRun = servers.maintenanceRuns?.[server.id]
  const [cleanup, setCleanup] = useState<{ key: string; run: string }>()
  const canClean = !!hold && !!servers.runtimeCleanups && !!heldRun && (!run || run.id === heldRun) &&
    !!servers.trust.list.data?.some(t => t.serverId === server.id && t.state === 'installed')
  const managed = !!hold && !!servers.shutdowns
  const [stop, setStop] = useState<{ id: string; hold?: string; managed: boolean }>()
  const stopId = stop?.id
  const staleStop = stopId !== run?.id || stop?.hold !== hold || stop?.managed !== managed || !!pending
  const [cluster, setCluster] = useState(false)
  const targets = server.members.filter(m => m.replicas.postgrest || m.replicas.functions || m.replicas.gateway)
  const gateways = targets.filter(m => m.replicas.gateway === 1)
  const supported = gateways.length >= 2 && targets.every(({ replicas: r }) =>
    [r.postgrest, r.functions].every(n => Number.isInteger(n) && n > 0 && n <= 100) && (r.gateway ?? 0) <= 1)
  const [open, setOpen] = useState(false)
  const [step, setStep] = useState('')
  const [failed, setFailed] = useState(false)
  const active = useRef(false)
  useEffect(() => () => { active.current = false }, [])

  async function start(shutdown = false) {
    if (disabled || active.current || pending || (hold && !shutdown) || (shutdown && (staleStop || !stopId))) return
    active.current = true
    setStarting(true)
    setOpen(false)
    setFailed(false)
    const { workspaces, trust, dcs, seeds, primaries, standbys } = servers
    function check(ok: unknown): asserts ok {
      if (!active.current || !ok) throw new Error('Startup paused')
    }
    async function read<T extends { serverId: string }>(list: {
      refetch: () => Promise<{ data?: T[] | null; isSuccess: boolean }>
    }) {
      check(active.current)
      const result = await list.refetch()
      check(result.isSuccess && result.data)
      return result.data.filter(r => r.serverId === server.id)
    }
    async function files(group: ServerFiles) {
      const [record] = await read(group.list)
      check(!record || (matchesServer(record, server) && (record.state === 'ready' || record.state === 'installed')))
      // A resumed workspace can contain the original etcd data. The
      // empty-directory probe would reject it. StartDCS/VerifyDCS checks
      // the pinned workspace and its directory ownership on every Agent.
      if (group === workspaces && record?.state === 'ready') return record
      await group.action.mutateAsync(record ? { kind: 'verify', server, record } : { kind: 'create', server })
      const [current] = await read(group.list)
      check(current && matchesServer(current, server) && (!record || current.id === record.id))
      return current
    }
    try {
      if (shutdown) {
        if (!stopId) return
        setStop(undefined)
        if (managed && hold) {
          setStep('')
          await servers.shutdown.mutateAsync({ id: server.id, key: hold, run: stopId })
          setStep('Lab stopped. Maintenance remains active.')
        } else {
          await shutdownLab(server, servers, stopId, () => active.current, setStep)
        }
        return
      }
      setStep('Server manifest')
      await servers.verify.mutateAsync({ item, server })
      setStep('Workspaces')
      const workspace = await files(workspaces)
      check(workspace.state === 'ready')
      setStep('Certificates')
      const certificates = await files(trust)
      check(certificates.state === 'installed')
      const { expiresAt } = certificates
      check(Date.parse(expiresAt) > Date.now() + startMargin)
      setStep('etcd')
      const inputs = { workspace, trust: certificates, server }
      const [existing] = await read(dcs.list)
      check(!existing || existing.state === 'running')
      const receipt = await dcs.action.mutateAsync(existing
        ? { ...inputs, kind: 'verify', run: existing } : { ...inputs, kind: 'start' })
      const [run] = await read(dcs.list)
      check(run?.state === 'running' && run.id === receipt?.id && matchesInputs(run, inputs))
      setStep('PostgreSQL initialization')
      const [previous] = await read(seeds.list)
      const [leader] = await read(primaries.list)
      check(!previous || (previous.state === 'initialized' && matchesSeed(previous, run)))
      // Offline seed verification must never run against a live primary.
      const seed = leader ? previous : (await seeds.action.mutateAsync({ previous, run, expiresAt })).seed
      check(seed && (!leader || (leader.state === 'running' && matchesPrimary(leader, run, seed))))
      setStep('Patroni primary A')
      const base = { seed, run, expiresAt }
      const started = await primaries.action.mutateAsync(leader
        ? { ...base, kind: 'verify', primary: leader } : { ...base, kind: 'start' })
      const [primary] = await read(primaries.list)
      check(primary?.state === 'running' && primary.id === started?.id && matchesPrimary(primary, run, seed))
      for (const seat of ['B', 'C'] as const) {
        setStep('Standby ' + seat)
        check(!(await read(standbys.switches.list)).some(s => s.state !== 'closed'))
        const record = (await read(standbys.list)).find(s => s.seat === seat)
        check(!record || record.state === 'running')
        const args = { primary, run, expiresAt, seat }
        await standbys.action.mutateAsync(record
          ? { ...args, kind: 'verify', record } : { ...args, kind: 'start' })
      }
      setStep('Private writer proxies')
      const replicas = await read(standbys.list)
      check(replicas.length === 2 && replicas.every(s => s.state === 'running' && matchesStandby(s, primary, run)))
      const planned = writerSeats(server)
      check(planned.length > 0)
      for (const { seat } of planned) {
        setStep('Private writer proxy ' + seat)
        check(!(await read(standbys.switches.list)).some(s => s.state !== 'closed'))
        const writers = await read(standbys.writers.list)
        check(writers.every(w => w.state === 'running' && matchesWriter(w, primary, run, server)))
        const record = writers.find(w => w.seat === seat)
        const args = { server, primary, run, seat, expiresAt }
        await standbys.writers.action.mutateAsync(record
          ? { ...args, kind: 'verify', record } : { ...args, kind: 'start' })
      }
      if (cluster) {
        setStep('Application prerequisites')
        const writers = await read(standbys.writers.list)
        check(supported && planned.length >= 2 && writers.length === planned.length &&
          writers.every(w => w.state === 'running' && matchesWriter(w, primary, run, server)))
        const args = { server, primary, run, expiresAt }
        const stable = async () => {
          check(!(await read(standbys.switches.list)).some(s => s.state !== 'closed'))
        }
        const routes = await read(standbys.gateways.list)
        const current = await read(standbys.apps.list)
        check(current.every(a => a.state === 'running' && matchesApp(a, primary, run, server)))
        if (!routes.length) {
          setStep('PostgREST and Functions')
          await stable()
          const batch = targets.map(m => m.seat).sort().join('')
          await standbys.apps.action.mutateAsync({ ...args, kind: 'start', seat: targets[0].seat, batch })
        }
        async function snapshot() {
          const apps = await read(standbys.apps.list)
          check(apps.length === targets.length && apps.every(a => a.state === 'running' &&
            enabled.every(k => (a[k] ?? 0) === (server.members.find(m => m.seat === a.seat)?.replicas[k] ?? 0)) &&
            matchesApp(a, primary, run, server) && a.requireJwt === apps[0].requireJwt))
          const rows = await read(standbys.gateways.list)
          check(rows.every(g => g.state === 'running' && g.perSeat && !g.localOnly &&
            gateways.some(m => m.seat === g.seat) && matchesGateway(g, primary, run, server) && matchesSnapshot(g, apps)))
          return { apps, rows }
        }
        setStep('Application readiness')
        await snapshot()
        for (const { seat } of gateways) {
          setStep('Private HTTP gateway ' + seat)
          const { apps, rows } = await snapshot()
          await stable()
          const record = rows.find(g => g.seat === seat)
          const input = { ...args, apps, seat }
          const result = await standbys.gateways.action.mutateAsync(record
            ? { ...input, kind: 'verify', record } : { ...input, kind: 'start', localOnly: false })
          check(result && (await snapshot()).rows.some(g => g.seat === seat && g.id === result.id))
        }
        await stable()
        check((await snapshot()).rows.length === gateways.length)
        setStep('Lab startup completed. Private REST and Functions are available at http://managed-gateway:8080 inside the project network.')
      } else if (active.current) setStep('Database startup completed with private writer proxies. Continue with application services below.')
    } catch {
      if (active.current) setFailed(true)
    } finally {
      setStarting(false)
      active.current = false
    }
  }

  return <div className="space-y-2 rounded-md border p-3">
    <div className="flex flex-wrap gap-2">
      {supported && <Button size="sm" disabled={disabled || !!hold} onClick={() => { setCluster(true); setOpen(true) }}>Start or resume HA lab</Button>}
      <Button size="sm" variant="outline" disabled={disabled || !!hold} onClick={() => { setCluster(false); setOpen(true) }}>Start or resume HA database</Button>
      {servers.holds && (hold || run?.state === 'running') && <Button size="sm" variant="outline" disabled={disabled || !!pending}
        onClick={() => setMaintenance({ key: hold || run!.id, release: !!hold })}>
        {hold ? 'End maintenance' : 'Enter maintenance'}
      </Button>}
      {run && <Button size="sm" variant="destructive" disabled={disabled || !!pending || run.state === 'starting'}
        onClick={() => setStop({ id: run.id, hold, managed })}>Stop HA lab</Button>}
      {canClean && hold && heldRun && <Button size="sm" variant="destructive" disabled={disabled || !!pending}
        onClick={() => setCleanup({ key: hold, run: heldRun })}>Remove HA runtime</Button>}
      {canPurge && hold && heldRun && <Button size="sm" variant="destructive" disabled={disabled || !!pending}
        onClick={() => setDeletion({ id: server.id, key: hold, run: heldRun, confirm: '' })}>Delete HA data</Button>}
    </div>
    <AlertDialog open={!!deletion} onOpenChange={value => { if (!value) setDeletion(undefined) }}>
      <AlertDialogContent>
        <AlertDialogHeader>
          <AlertDialogTitle>Permanently delete data for {server.slug}?</AlertDialogTitle>
          <AlertDialogDescription>
            This removes the three seats’ PostgreSQL data and configuration volumes, etcd data and workspaces.
            Backups, recovery copies and external object storage are retained. Once accepted, deletion cannot be cancelled.
          </AlertDialogDescription>
        </AlertDialogHeader>
        <label>Type DELETE {server.id}
          <input autoComplete="off" className="w-full rounded border p-2 font-mono" value={deletion?.confirm ?? ''}
            onChange={e => deletion && setDeletion({ ...deletion, confirm: e.target.value })} />
        </label>
        <AlertDialogFooter>
          <AlertDialogCancel>Cancel</AlertDialogCancel>
          <AlertDialogAction disabled={disabled || !!pending || !canPurge || deletion?.key !== hold ||
            deletion?.run !== heldRun || deletion?.id !== server.id || deletion?.confirm !== 'DELETE ' + server.id}
            onClick={() => { if (deletion) { setDeletion(undefined); servers.purge.mutate(deletion) } }}>Permanently delete data</AlertDialogAction>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>
    {purging && <p role="status">Manager is deleting data. Maintenance stays active until all seats confirm.</p>}
    {!pending && servers.purge.variables?.id === server.id && servers.purge.variables.key === hold &&
      (servers.purge.isError && canPurge ? <p role="alert">Deletion unconfirmed. Check all three nodes before retrying.</p> :
        servers.purge.isSuccess && <p role="status">HA data deletion confirmed by all three seats.</p>)}
    <AlertDialog open={!!cleanup} onOpenChange={value => { if (!value) setCleanup(undefined) }}>
      <AlertDialogContent>
        <AlertDialogHeader>
          <AlertDialogTitle>Remove the runtime for {server.slug}?</AlertDialogTitle>
          <AlertDialogDescription>
            Move all traffic away first. Manager will stop services and remove installed runtime certificates on all three seats.
            Database volumes, workspaces and the allocation will remain. Reinstall certificates before restarting.
            Closing this page will not cancel cleanup.
          </AlertDialogDescription>
        </AlertDialogHeader>
        <AlertDialogFooter>
          <AlertDialogCancel>Cancel</AlertDialogCancel>
          <AlertDialogAction variant="destructive"
            disabled={disabled || !!pending || !canClean || cleanup?.key !== hold || cleanup?.run !== heldRun}
            onClick={() => {
              if (!cleanup) return
              setCleanup(undefined)
              setStep('')
              servers.cleanup.mutate({ id: server.id, ...cleanup })
            }}>Traffic moved, remove runtime</AlertDialogAction>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>
    {cleaning && <p role="status">Manager is removing the runtime. It will retry unfinished steps after a restart.</p>}
    {!pending && servers.purge.variables?.id !== server.id && servers.cleanup.variables?.id === server.id && servers.cleanup.variables.key === hold &&
      (servers.cleanup.isError ? <p role="alert">Runtime cleanup unconfirmed. Refresh the inventory.</p> :
        servers.cleanup.isSuccess && <p role="status">Runtime removed. Database volumes are retained.</p>)}
    {pending && !cleaning && !purging && <p role="status">Manager is stopping the HA lab. It will retry unfinished steps after a restart. Maintenance remains active.</p>}
    {!pending && run && servers.shutdown.isError && servers.shutdown.variables.id === server.id &&
      <p role="alert">Shutdown unconfirmed. Refresh the inventory before retrying.</p>}
    {hold && !pending && <p role="status" className="text-sm">Maintenance active. Manager blocks startup and switchover. Running services remain online until stopped.</p>}
    {servers.maintenance.isError && servers.maintenance.variables.id === server.id &&
      <p role="alert">Maintenance change unconfirmed. Refresh allocations and check for pending starts or switchovers.</p>}
    <AlertDialog open={!!maintenance} onOpenChange={value => { if (!value) setMaintenance(undefined) }}>
      <AlertDialogContent>
        <AlertDialogHeader>
          <AlertDialogTitle>{maintenance?.release ? 'End' : 'Enter'} maintenance for {server.slug}?</AlertDialogTitle>
          <AlertDialogDescription>{maintenance?.release
            ? 'Allow starts and switchovers again. Stopped services stay off until you start them.'
            : 'Block new starts and switchovers across Manager sessions and restarts. Traffic and running services stay unchanged. Use Stop HA lab after moving traffic away.'}</AlertDialogDescription>
        </AlertDialogHeader>
        <AlertDialogFooter>
          <AlertDialogCancel>Cancel</AlertDialogCancel>
          <AlertDialogAction disabled={disabled || !!pending || !maintenance || maintenance.key !== (hold || run?.id)}
            onClick={() => { if (maintenance) { setMaintenance(undefined); servers.maintenance.mutate({ id: server.id, ...maintenance }) } }}>
            {maintenance?.release ? 'Allow startup' : 'Block startup'}
          </AlertDialogAction>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>
    <AlertDialog open={!!stopId} onOpenChange={value => { if (!value) setStop(undefined) }}>
      <AlertDialogContent>
        <AlertDialogHeader>
          <AlertDialogTitle>Stop all services for {server.slug}?</AlertDialogTitle>
          <AlertDialogDescription>
            Move traffic away first. This interrupts HTTP and SQL connections on {server.members.map(m => m.nodeId).join(', ')}.
            Gateways, apps, writer proxies, standbys, Patroni and etcd will stop in order.
            Database volumes, workspaces, certificates and the allocation stay in place.
            {managed ? 'Manager will continue after this page closes and resume after a restart. Maintenance stays active.' :
              'Keep this page open. If interrupted, use Stop HA lab again to finish.'}
          </AlertDialogDescription>
        </AlertDialogHeader>
        <AlertDialogFooter>
          <AlertDialogCancel>Cancel</AlertDialogCancel>
          <AlertDialogAction variant="destructive" disabled={disabled || staleStop} onClick={() => void start(true)}>
            Traffic moved, stop lab
          </AlertDialogAction>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>
    {!supported && <p className="text-sm">Combined startup requires paired PostgREST and Functions replicas and one gateway on each of at least two application seats.</p>}
    {step && <p role={failed ? 'alert' : 'status'} className="text-sm">
      {failed ? 'Paused at ' + step + '. Check the individual controls below before resuming. No rollback was requested.' : step}
    </p>}
    <AlertDialog open={open} onOpenChange={setOpen}>
      <AlertDialogContent>
        <AlertDialogHeader>
          <AlertDialogTitle>Start the {cluster ? 'HA lab' : 'lab database'} for {server.slug}?</AlertDialogTitle>
          <AlertDialogDescription>
            Prepare persistent workspaces and private certificates on {server.members.map(m => m.nodeId).join(', ')}.
            Start etcd, initialize PostgreSQL on A and clone it to B and C using Patroni.
            Start private writer proxies on {writerSeats(server).map(m => m.seat).join(', ')}. Enable writer support on all three Agents first. No host ports are published.
            {cluster && <span className="my-2 block">Start PostgREST and Functions on {targets.map(m => m.seat).join(', ')} and private Envoy gateways on {gateways.map(m => m.seat).join(', ')} routing to all app seats. Enable HA apps first. The gateways do not enforce authentication. Keep them private. Additional services for new replicas: {enabled.map(k => serviceLabels[k]).join(', ') || 'none'}. {enabled.includes('auth') && 'Email signup is automatically confirmed in this lab.'}</span>}
            Existing completed steps will be checked. Automatic promotion stays disabled.
            {item.plan.replication === 'strict_sync' && ' Strict synchronous replication may block writes until a standby joins. '}
            Keep this page open. Leaving stops subsequent steps and preserves completed work.
          </AlertDialogDescription>
        </AlertDialogHeader>
        <AlertDialogFooter>
          <AlertDialogCancel>Cancel</AlertDialogCancel>
          <AlertDialogAction disabled={disabled || !!hold} onClick={() => void start()}>{cluster ? 'Confirm lab startup' : 'Confirm database startup'}</AlertDialogAction>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>
  </div>
}
