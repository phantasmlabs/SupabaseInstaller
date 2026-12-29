import type { HAServer } from './types'
import { matchesInputs } from './useDCS'
import { matchesPrimary } from './usePrimaries'
import { matchesServer } from './useServerFiles'
import type { useServers } from './useServers'
import { matchesStandby } from './useStandbys'
import { matchesApp, matchesGateway, matchesSnapshot, matchesWriter } from './useWriters'

type Row = { serverId: string; id: string }
type List<T> = { refetch: () => Promise<{ data?: T[] | null; isSuccess: boolean }> }

// Only stop the generation the operator confirmed. Re-read durable Manager
// records at every boundary, including after the last DELETE in each group.
export async function shutdownLab(server: HAServer, servers: ReturnType<typeof useServers>, runId: string,
  active: () => boolean, progress: (step: string) => void) {
  const { workspaces, trust, dcs, seeds, primaries, standbys } = servers
  function check(ok: unknown): asserts ok {
    if (!active() || !ok) throw new Error('Shutdown paused')
  }
  async function read<T extends Row>(list: List<T>) {
    check(active())
    const result = await list.refetch()
    check(result.isSuccess && result.data)
    return result.data.filter(row => row.serverId === server.id)
  }
  progress('Shutdown inventory')
  const [run] = await read(dcs.list)
  const [workspace] = await read(workspaces.list)
  const [certificates] = await read(trust.list)
  check(run && run.id === runId && run.state !== 'starting' && workspace?.state === 'ready' &&
    certificates?.state === 'installed' && matchesServer(workspace, server) && matchesServer(certificates, server))
  const inputs = { workspace, trust: certificates, server }
  check(matchesInputs(run, inputs))
  const [primary] = await read(primaries.list)
  const [seed] = await read(seeds.list)
  check(!seed || seed.state === 'initialized')
  const { expiresAt } = certificates
  const { gateways, apps, writers, switches } = standbys
  const routes = await read(gateways.list)
  const services = await read(apps.list)
  const proxies = await read(writers.list)
  const copies = await read(standbys.list)
  async function stable() {
    check(!(await read(switches.list)).length)
  }
  await stable()
  if (primary) {
    check(primary.state !== 'starting' && seed && matchesPrimary(primary, run, seed))
    check(routes.every(r => matchesGateway(r, primary, run, server) && matchesSnapshot(r, services)) &&
      services.every(r => matchesApp(r, primary, run, server)) && proxies.every(r => matchesWriter(r, primary, run, server)) &&
      copies.every(r => matchesStandby(r, primary, run)) &&
      [...routes, ...services, ...proxies, ...copies].every(r => r.state !== 'starting'))
    const base = { kind: 'stop' as const, run, server, primary, expiresAt }
    async function stopGroup<T extends Row & { seat: string }>(name: string, records: T[], list: List<T>, stop: (row: T) => Promise<unknown>) {
      const remaining = new Set(records.map(r => r.id))
      for (const record of records) {
        progress('Stopping ' + name + ' ' + record.seat)
        await stable()
        const current = await read(list)
        check(current.length === remaining.size && current.every(r => remaining.has(r.id)))
        await stop(record)
        remaining.delete(record.id)
      }
      check(!(await read(list)).length)
    }
    await stopGroup('gateway', routes, gateways.list, record => gateways.action.mutateAsync({ ...base, record, seat: record.seat, apps: services }))
    await stopGroup('apps', services, apps.list, record => apps.action.mutateAsync({ ...base, record, seat: record.seat }))
    await stopGroup('writer', proxies, writers.list, record => writers.action.mutateAsync({ ...base, record, seat: record.seat }))
    await stopGroup('standby', copies, standbys.list, record => standbys.action.mutateAsync({ ...base, record, seat: record.seat }))
    progress('Stopping Patroni')
    await stable()
    await primaries.action.mutateAsync({ ...base, seed })
  } else {
    check(!routes.length && !services.length && !proxies.length && !copies.length)
  }
  progress('Stopping etcd')
  check(!(await read(primaries.list)).length)
  check((await read(dcs.list))[0]?.id === run.id)
  await dcs.action.mutateAsync({ ...inputs, run, kind: 'stop' })
  check(!(await read(dcs.list)).length)
  progress('Lab stopped. Database volumes, workspaces, certificates and the allocation were preserved.')
}
