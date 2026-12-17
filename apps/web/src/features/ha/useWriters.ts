import { extraServices } from './types'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { APIError, apiFetch } from '@/api/client'
import type { HAApp, HADCS, HAGateway, HAPrimary, HAServer, HAWriter } from './types'
import { startMargin } from './useDCS'
import { readPrimary } from './usePrimaries'

function readSeat(raw: HAWriter | HAApp) {
  const record = readPrimary(raw)
  const { primaryId, nodeId, seat } = raw
  if (typeof primaryId !== 'string' || !/^[0-9a-f]{32}$/.test(primaryId) ||
    [record.id, record.serverId, record.seedId, record.workspaceId, record.dcsId].includes(primaryId) ||
    !['A', 'B', 'C'].includes(seat) || typeof nodeId !== 'string' || !nodeId) {
    throw new Error('Invalid seat record.')
  }
  return { ...record, primaryId, nodeId, seat }
}

function readWriter(raw: HAWriter): HAWriter {
  if (raw.port !== 5432) throw new Error('Invalid proxy port.')
  return { ...readSeat(raw), port: raw.port }
}

function readApp(raw: HAApp): HAApp {
  if ((raw.requireJwt !== undefined && typeof raw.requireJwt !== 'boolean') || ![raw.rest, raw.functions].every(n => Number.isInteger(n) && n > 0 && n <= 100)) {
    throw new Error('Invalid application replica counts.')
  }
  for (const key of extraServices) {
    const count = raw[key] ?? 0
    if (!Number.isInteger(count) || count < 0 || count > 100) throw new Error('Invalid service count.')
  }
  if (raw.storage && !/^[0-9a-f]{64}$/.test(raw.storageBackendSHA256 ?? '')) throw new Error('Missing shared storage identity.')
  if (raw.authManualLinking !== undefined && (typeof raw.authManualLinking !== "boolean" || (raw.authManualLinking && !raw.authApi))) throw new Error("Invalid manual linking configuration.")
  if (raw.authApi !== undefined || raw.authSite !== undefined) {
    if (!raw.auth || ![raw.authApi, raw.authSite].every(host => typeof host === 'string' && /^https:\/\/[a-z0-9.-]+$/.test(host))) throw new Error('Invalid Auth origins.')
  }
  return { ...readSeat(raw), authManualLinking: raw.authManualLinking, authEgress: raw.authEgress, authApi: raw.authApi, authSite: raw.authSite, auth: raw.auth, storage: raw.storage, supavisor: raw.supavisor,
    storageBackendSHA256: raw.storageBackendSHA256, rest: raw.rest, functions: raw.functions, requireJwt: raw.requireJwt === true }
}

export function writerSeats(server: HAServer) {
  return server.members.filter(m => Number.isInteger(m.ports.writer) && m.ports.writer > 0 && m.ports.writer <= 65535)
}

function matchesSeat(w: HAWriter | HAApp, primary: HAPrimary, run: HADCS, server: HAServer) {
  return w.primaryId === primary.id && w.seedId === primary.seedId && w.systemId === primary.systemId &&
    w.serverId === primary.serverId && w.serverId === server.id && w.dcsId === run.id &&
    w.workspaceId === run.workspaceId && w.manifestSha256 === run.manifestSha256 && w.id !== run.trustId &&
    run.members.some(m => m.seat === w.seat && m.nodeId === w.nodeId)
}

export function matchesWriter(w: HAWriter, primary: HAPrimary, run: HADCS, server: HAServer) {
  return matchesSeat(w, primary, run, server) && writerSeats(server).some(m => m.seat === w.seat && m.nodeId === w.nodeId)
}

export function matchesApp(w: HAApp, primary: HAPrimary, run: HADCS, server: HAServer) {
  return matchesSeat(w, primary, run, server) && server.members.some(m => m.seat === w.seat && m.nodeId === w.nodeId &&
    extraServices.every(k => !w[k] || m.replicas[k] === w[k]) && m.replicas.postgrest >= w.rest && m.replicas.functions >= w.functions)
}

function readGateway(raw: HAGateway): HAGateway {
  const { id, serverId, primaryId, nodeId, seat, state, createdAt, updatedAt } = raw
  const apps = raw.apps.map(readApp)
  if ((raw.localOnly !== undefined && typeof raw.localOnly !== 'boolean') ||
    (raw.localOnly && (raw.perSeat !== true || apps.length !== 1)) || (raw.perSeat !== undefined && typeof raw.perSeat !== 'boolean') || typeof id !== 'string' || !/^[0-9a-f]{32}$/.test(id) ||
    !['starting', 'running', 'stopping', 'stopped'].includes(state) ||
    typeof createdAt !== 'string' || typeof updatedAt !== 'string' || !(Date.parse(createdAt) <= Date.parse(updatedAt)) ||
    !apps.some(a => a.seat === seat && a.nodeId === nodeId) || new Set(apps.map(a => a.id)).size !== apps.length ||
    new Set(apps.map(a => a.seat)).size !== apps.length ||
    apps.some(a => a.serverId !== serverId || a.primaryId !== primaryId || a.state !== 'running' ||
      [a.id, a.serverId, a.primaryId, a.seedId, a.workspaceId, a.dcsId].includes(id))) {
    throw new Error('Invalid gateway receipt.')
  }
  return { id, serverId, primaryId, nodeId, seat, state, createdAt, updatedAt, apps, perSeat: raw.perSeat === true, localOnly: raw.localOnly === true }
}

export function matchesGateway(gateway: HAGateway, primary: HAPrimary, run: HADCS, server: HAServer) {
  return gateway.id !== run.trustId && gateway.apps.every(a => matchesApp(a, primary, run, server))
}

export function matchesSnapshot(gateway: HAGateway, apps: HAApp[]) {
  if (gateway.localOnly) apps = apps.filter(a => a.seat === gateway.seat)
  return gateway.apps.length === apps.length && gateway.apps.every(a => apps.some(row =>
    row.id === a.id && !!row.authManualLinking === !!a.authManualLinking && row.authEgress === a.authEgress && row.authApi === a.authApi && row.authSite === a.authSite && extraServices.every(k => row[k] === a[k]) && row.storageBackendSHA256 === a.storageBackendSHA256 && !!row.requireJwt === !!a.requireJwt && row.seat === a.seat && row.state === 'running' &&
    row.createdAt === a.createdAt && row.updatedAt === a.updatedAt))
}

type Request<T> = { primary: HAPrimary; run: HADCS; server: HAServer; seat: HAWriter['seat']; expiresAt: string; apps?: HAApp[] } &
  ({ kind: 'start'; batch?: string; localOnly?: boolean; replicas?: Pick<HAApp, 'rest' | 'functions'> } | { kind: 'verify' | 'stop'; record: T })

export function useWriters(enabled: boolean) {
  return useSeatRuns(enabled, 'writers', readWriter, matchesWriter)
}

export function useApps(enabled: boolean) {
  return useSeatRuns(enabled, 'apps', readApp, matchesApp)
}

export function useGateways(enabled: boolean) {
  return useSeatRuns(enabled, 'gateways', readGateway, matchesGateway)
}

function useSeatRuns<T extends HAWriter | HAApp | HAGateway>(enabled: boolean, resource: 'apps' | 'writers' | 'gateways', read: (raw: T) => T,
  matches: (w: T, primary: HAPrimary, run: HADCS, server: HAServer) => boolean) {
  const client = useQueryClient()
  const path = '/api/ha/' + resource
  const queryKey = ['ha-preflight', resource]
  const action = useMutation({
    retry: false, networkMode: 'always',
    mutationFn: async (request: Request<T>) => {
      const { primary, run, server, seat, kind, expiresAt } = request
      if (primary.dcsId !== run.id || primary.serverId !== run.serverId || server.id !== run.serverId ||
        !(resource === 'writers' ? writerSeats(server) : server.members).some(m => m.seat === seat) ||
        (kind !== 'start' && (request.record.seat !== seat || !matches(request.record, primary, run, server)))) {
        throw new Error('Mismatched seat operation.')
      }
      if (kind === 'stop') {
        const result = await apiFetch<unknown>(path + '/' + request.record.id, { method: 'DELETE' })
        if (result !== undefined) throw new Error('Unexpected shutdown receipt.')
        return null
      }
      if (primary.state !== 'running' || !(Date.parse(expiresAt) > Date.now() + (kind === 'start' ? startMargin : 0))) {
        throw new Error('Check primary and certificate status.')
      }
      if (kind === 'start' && request.batch !== undefined) {
        const seats = request.batch
        if (resource !== 'apps' || !['AB', 'AC', 'BC', 'ABC'].includes(seats) || seats[0] !== seat) throw new Error('Invalid seats.')
        const result = await apiFetch<{ apps: HAApp[] }>('/api/ha/servers/' + server.id + '/app-batches/' + seats, { method: 'POST' })
        const apps = result.apps.map(readApp)
        if (apps.map(a => a.seat).join('') !== seats || new Set(apps.map(a => a.id)).size !== seats.length ||
          apps.some(a => a.state !== 'running' || !matchesApp(a, primary, run, server) || a.requireJwt !== apps[0].requireJwt)) {
          throw new Error('Unexpected application batch.')
        }
        return { id: apps[0].id, checked: Date.now() }
      }
      const localOnly = resource === 'gateways' && (request.kind === 'start' ? !!request.localOnly : 'localOnly' in request.record && !!request.record.localOnly)
      const url = kind === 'start' ? '/api/ha/servers/' + server.id + '/' + resource + '/' + seat + (localOnly ? '/local' : '') : path + '/' + request.record.id + '/verify'
      const replicas = kind === 'start' && resource === 'apps' ? request.replicas : undefined
      const record = read(await apiFetch<T>(url + (replicas ? '/replicas' : ''), { method: 'POST', body: JSON.stringify(replicas) }))
      if (record.seat !== seat || record.state !== 'running' || !matches(record, primary, run, server) ||
        (replicas && (!('rest' in record) || replicas.rest !== record.rest || replicas.functions !== record.functions)) ||
        ('apps' in record && (!!record.localOnly !== localOnly || !request.apps || !matchesSnapshot(record, request.apps) ||
          (kind === 'verify' && 'apps' in request.record && record.perSeat !== request.record.perSeat))) ||
        (kind === 'verify' && (record.id !== request.record.id || record.createdAt !== request.record.createdAt))) {
        throw new Error('Unexpected seat receipt.')
      }
      return { id: record.id, checked: Date.now() }
    },
    onSettled: () => client.invalidateQueries({ queryKey }),
  })
  const list = useQuery<T[] | null>({
    queryKey, enabled, gcTime: 0, staleTime: 0, retry: false,
    refetchInterval: query => query.state.data?.some(w => w.state === 'starting' || w.state === 'stopping') ? 5000 : false,
    queryFn: async ({ signal }) => {
      try {
        const response = await apiFetch<Record<typeof resource, T[]>>(path, { signal })
        const records = response[resource].map(read).filter(w => w.state !== 'stopped')
        if (new Set(records.map(w => w.id)).size !== records.length ||
          new Set(records.map(w => w.serverId + w.seat)).size !== records.length) throw new Error('Duplicate seat records.')
        if (resource === 'gateways') {
          const servers = new Map<string, HAGateway>()
          const primaries = new Map<string, string>()
          for (const row of records) {
            if (!('apps' in row)) throw new Error('Missing gateway snapshot.')
            const previous = servers.get(row.serverId)
            if ((previous && (!row.perSeat || !previous.perSeat || previous.primaryId !== row.primaryId ||
              previous.localOnly !== row.localOnly || (!row.localOnly && !matchesSnapshot(previous, row.apps)))) ||
              (primaries.has(row.primaryId) && primaries.get(row.primaryId) !== row.serverId)) {
              throw new Error('Conflicting gateway receipts.')
            }
            servers.set(row.serverId, row)
            primaries.set(row.primaryId, row.serverId)
          }
        }
        return records
      } catch (error) {
        if (error instanceof APIError && [404, 405].includes(error.status) && client.getQueryData(queryKey) == null) return null
        throw error
      }
    },
  })
  return { action, list }
}
