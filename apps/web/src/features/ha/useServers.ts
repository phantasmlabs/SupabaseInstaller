import { useEffect, useRef } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { apiFetch } from '@/api/client'
import { projectSlugPattern } from '../projects/projectSlug'
import { sameCounts, seatAllocation } from './seats'
import { reservationKeys, seats, type HAAllocation, type HAServer } from './types'
import { useStandbys } from './useStandbys'
import { usePrimaries } from './usePrimaries'
import { useSeeds } from './useSeeds'
import { useDCS } from './useDCS'
import { useServerFiles } from './useServerFiles'

const path = '/api/ha/servers'
const itemPath = (id: string) => path + '/' + encodeURIComponent(id)
const digest = /^[0-9a-f]{64}$/

export function validSlug(slug: unknown) {
  return typeof slug === 'string' && projectSlugPattern.test(slug)
}

// Only keep the fields of the public startup manifest. Extra response
// metadata must never become part of a downloaded file.
function readServer(raw: HAServer): HAServer {
  const { id, allocationId, scope, slug, state, configSha256, manifestSha256, generation, createdAt } = raw
  if (!id || id !== allocationId || !/^[a-z0-9_-]+$/.test(id) || !validSlug(slug) || !scope ||
    (state !== 'prepared' && state !== 'retired') || generation !== 1 || !Number.isFinite(Date.parse(createdAt)) ||
    !digest.test(configSha256) || !digest.test(manifestSha256) || !Array.isArray(raw.members) || raw.members.length !== seats.length) {
    throw new Error('Unexpected server identity. Refresh allocations to check the current state.')
  }
  const members = raw.members.map(({ seat, nodeId, generation, initialization, ports, replicas }) =>
    ({ seat, nodeId, generation, initialization, ports, replicas }))
  return { id, allocationId, scope, slug, state, configSha256, manifestSha256, generation, createdAt, members }
}

export function matchesAllocation(server: HAServer, item: HAAllocation) {
  return server.id === item.id && server.scope === item.scope && server.configSha256 === item.configSha256 &&
    Date.parse(server.createdAt) >= Date.parse(item.createdAt) && server.members.every((m, index) => {
      const seat = item.plan.members[index]
      const expected = seatAllocation(item.plan, index)
      return m.seat === seats[index] && m.nodeId === seat.nodeId && m.generation === seat.generation &&
        m.initialization === (index === 0 ? 'bootstrap' : 'standby_clone') &&
        sameCounts(m.ports, expected.ports) && sameCounts(m.replicas, expected.services)
    })
}

export function useServerList(enabled: boolean) {
  return useQuery({
    queryKey: reservationKeys.servers, enabled, retry: false, gcTime: 0, staleTime: 0,
    queryFn: async ({ signal }) => {
      const data = await apiFetch<{ servers: HAServer[]; maintenance?: Record<string, string>; shutdowns?: Record<string, string>; dataPurges?: Record<string,string>; runtimeCleanups?: Record<string,string>; maintenanceRuns?: Record<string,string> }>(path, { signal })
      const servers = data.servers.map(readServer)
      if (new Set(servers.map(s => s.id)).size !== servers.length) throw new Error('Duplicate server identity.')
      const holds = data.maintenance
      if (holds !== undefined && (!holds || typeof holds !== 'object' || Array.isArray(holds) ||
        Object.entries(holds).some(([key, token]) => ![key, token].every(v => typeof v === 'string' && /^[a-f0-9]{32}$/.test(v))))) {
        throw new Error('Invalid maintenance inventory.')
      }
      const { shutdowns, runtimeCleanups, dataPurges, maintenanceRuns } = data
      for (const records of [shutdowns, runtimeCleanups, dataPurges, maintenanceRuns]) {
        if (records !== undefined && (!records || typeof records !== 'object' || Array.isArray(records) ||
          Object.entries(records).some(([id, run]) => !holds?.[id] || !servers.some(s => s.id === id) ||
            typeof run !== 'string' || !/^[a-f0-9]{32}$/.test(run) || (maintenanceRuns && maintenanceRuns[id] !== run)))) {
          throw new Error('Invalid maintenance operation inventory.')
        }
      }
      if ((runtimeCleanups || dataPurges) && !maintenanceRuns) throw new Error('Missing maintenance runs.')
      return { servers, holds, shutdowns, runtimeCleanups, dataPurges, maintenanceRuns, pending: { ...shutdowns, ...runtimeCleanups, ...dataPurges } }
    },
    refetchInterval: query => Object.keys(query.state.data?.pending ?? {}).length ? 3000 : false,
  })
}

export function useServers(enabled: boolean, reconcile: () => Promise<unknown>) {
  const client = useQueryClient()
  const inventory = useServerList(enabled)
  const shutdowns = inventory.data?.shutdowns
  const pending = inventory.data?.pending
  const previous = useRef<Record<string, string>>({})
  useEffect(() => {
    if (!pending) return
    if (Object.entries(previous.current).some(([id, run]) => pending[id] !== run)) {
      void client.invalidateQueries({ queryKey: ['ha-preflight'] })
    }
    previous.current = pending
  }, [pending, client])
  const shutdown = useMutation({
    retry: false, networkMode: 'always',
    mutationFn: async ({ id, key, run }: { id: string; key: string; run: string }) => {
      if (!shutdowns || pending?.[id] || inventory.data?.holds?.[id] !== key) throw new Error('Refresh maintenance status.')
      const response = await apiFetch<unknown>(itemPath(id) + '/maintenance/' + encodeURIComponent(key) +
        '/shutdown/' + encodeURIComponent(run), { method: 'POST' })
      if (response !== undefined) throw new Error('Refresh shutdown status.')
    },
    onSettled: () => client.invalidateQueries({ queryKey: ['ha-preflight'] }),
  })
  const cleanup = useMutation({
    retry: false, networkMode: 'always',
    mutationFn: async ({ id, key, run }: { id: string; key: string; run: string }) => {
      if (!inventory.data?.runtimeCleanups || pending?.[id] || inventory.data.holds?.[id] !== key ||
        inventory.data.maintenanceRuns?.[id] !== run) throw new Error('Refresh the maintenance run.')
      const response = await apiFetch<unknown>(itemPath(id) + '/maintenance/' + encodeURIComponent(key) +
        '/runtime/' + encodeURIComponent(run), { method: 'DELETE' })
      if (response !== undefined) throw new Error('Refresh runtime cleanup status.')
    },
    onSettled: () => client.invalidateQueries({ queryKey: ['ha-preflight'] }),
  })
  const purge = useMutation({
    retry: false, networkMode: 'always',
    mutationFn: async ({ id, key, run, confirm }: { id: string; key: string; run: string; confirm: string }) => {
      if (confirm !== 'DELETE ' + id || !inventory.data?.dataPurges || pending?.[id] ||
        inventory.data.holds?.[id] !== key || inventory.data.maintenanceRuns?.[id] !== run) {
        throw new Error('Refresh the maintenance run.')
      }
      const response = await apiFetch<unknown>(itemPath(id) + '/maintenance/' + encodeURIComponent(key) +
        '/data/' + encodeURIComponent(run), { method: 'DELETE', body: JSON.stringify({ confirm }) })
      if (response !== undefined) throw new Error('Refresh data deletion status.')
    },
    onSettled: () => client.invalidateQueries({ queryKey: ['ha-preflight'] }),
  })
  const list = { ...inventory, data: inventory.data?.servers }
  const holds = inventory.data?.holds
  const maintenance = useMutation({
    retry: false, networkMode: 'always',
    mutationFn: async ({ id, key, release }: { id: string; key: string; release: boolean }) => {
      const response = await apiFetch<unknown>(itemPath(id) + '/maintenance/' + encodeURIComponent(key),
        { method: release ? 'DELETE' : 'POST' })
      if (response !== undefined) throw new Error('Refresh maintenance status.')
    },
    onSettled: reconcile,
  })
  const prepare = useMutation({
    retry: false, networkMode: 'always',
    mutationFn: async ({ item, slug }: { item: HAAllocation; slug: string }) => {
      if (!validSlug(slug)) throw new Error('Check the server slug.')
      const server = readServer(await apiFetch<HAServer>('/api/ha/allocations/' + encodeURIComponent(item.id) + '/server', {
        method: 'POST', body: JSON.stringify({ slug }),
      }))
      if (server.state !== 'prepared' || server.slug !== slug || !matchesAllocation(server, item)) {
        throw new Error('The returned server identity does not match this allocation.')
      }
      return server
    },
    onSettled: reconcile,
  })
  const verify = useMutation({
    retry: false, networkMode: 'always',
    mutationFn: async ({ item, server }: { item: HAAllocation; server: HAServer }) => {
      const checked = readServer(await apiFetch<HAServer>(itemPath(server.id) + '/verify', { method: 'POST' }))
      if (checked.state !== 'prepared' || checked.slug !== server.slug || checked.createdAt !== server.createdAt ||
        checked.manifestSha256 !== server.manifestSha256 || !matchesAllocation(checked, item)) {
        throw new Error('The server manifest changed. Refresh allocations and check again.')
      }
      return Date.now()
    },
    onError: reconcile,
  })
  const prepared = enabled && inventory.isSuccess && inventory.data.servers.some(s => s.state === 'prepared')
  const trust = useServerFiles('trust', prepared)
  const workspaces = useServerFiles('workspaces', prepared)
  // A completed runtime cleanup removes trust and stops DCS. Keep the
  // offline inventory live for the separately authorized data operation.
  const offline = prepared && !!inventory.data.dataPurges && inventory.data.servers.some(s =>
    inventory.data.maintenanceRuns?.[s.id] && trust.list.isSuccess && Array.isArray(trust.list.data) && !trust.list.data.some(t => t.serverId === s.id) &&
    workspaces.list.data?.some(w => w.serverId === s.id && w.state === 'ready'))
  const dcs = useDCS(offline || prepared && !!trust.list.data?.some(t => t.state === 'installed' &&
    workspaces.list.data?.some(w => w.serverId === t.serverId && w.state === 'ready')))
  const running = prepared && dcs.list.isSuccess && !!dcs.list.data?.some(r => r.state === 'running')
  const seeds = useSeeds(running || offline)
  const primaries = usePrimaries(running, seeds.action.reset)
  const standbys = useStandbys(running && !!primaries.list.data?.length)
  const retire = useMutation({
    retry: false, networkMode: 'always',
    mutationFn: async (id: string) => {
      const result = await apiFetch<unknown>(itemPath(id), { method: 'DELETE' })
      if (result !== undefined) throw new Error('Unexpected retirement response. Check the server state.')
    },
    onSettled: (_, error) => {
      // A different administrator may have prepared files after our last read.
      if (error) {
        trust.refresh()
        workspaces.refresh()
      }
      return reconcile()
    },
  })
  const provision = useMutation({
    retry: false, networkMode: 'always',
    mutationFn: async ({ id, slug, confirm }: { id: string; slug: string; confirm: string }) => {
      if (!validSlug(slug) || confirm !== 'CREATE ' + slug) throw new Error('Check the server identity.')
      const receipt = await apiFetch<{ serverId: string; slug: string; state: string }>(
        '/api/ha/allocations/' + encodeURIComponent(id) + '/create',
        { method: 'POST', body: JSON.stringify({ slug, confirm }) },
      )
      if (receipt?.serverId !== id || receipt.slug !== slug || receipt.state !== 'private-ready') {
        throw new Error('Unexpected cluster creation receipt.')
      }
      return receipt
    },
    onSettled: () => client.invalidateQueries({ queryKey: ['ha-preflight'] }),
  })
  useEffect(() => {
    if (!provision.isPending) return
    const timer = window.setInterval(() => {
      void client.invalidateQueries({ queryKey: ['ha-preflight'] }, { cancelRefetch: false })
    }, 5000)
    return () => window.clearInterval(timer)
  }, [client, provision.isPending])
  const busy = provision.isPending || purge.isPending || cleanup.isPending || shutdown.isPending || maintenance.isPending || prepare.isPending || verify.isPending || retire.isPending || trust.action.isPending || workspaces.action.isPending || dcs.action.isPending || seeds.action.isPending || primaries.action.isPending || standbys.action.isPending || standbys.switches.action.isPending || standbys.writers.action.isPending || standbys.apps.action.isPending || standbys.gateways.action.isPending
  return { list, provision, holds, shutdowns, shutdown, cleanup, purge, dataPurges: inventory.data?.dataPurges, runtimeCleanups: inventory.data?.runtimeCleanups, maintenanceRuns: inventory.data?.maintenanceRuns, maintenance, prepare, verify, retire, trust, workspaces, dcs, seeds, primaries, standbys, busy, ready: list.isSuccess && list.fetchStatus === 'idle' && !busy }
}
