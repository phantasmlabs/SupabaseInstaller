import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { APIError, apiFetch } from '@/api/client'
import type { HADCS, HAPrimary, HAStandby } from './types'
import { startMargin } from './useDCS'
import { useApps, useGateways, useWriters } from './useWriters'
import { useSwitches } from './useSwitches'
import { readPrimary } from './usePrimaries'

const path = '/api/ha/standbys'
const queryKey = ['ha-preflight', 'standbys']

function readStandby(raw: HAStandby): HAStandby {
  const record = readPrimary(raw)
  const { primaryId, seat, nodeId } = raw
  if (typeof primaryId !== 'string' || !/^[0-9a-f]{32}$/.test(primaryId) ||
    [record.id, record.serverId, record.seedId, record.workspaceId, record.dcsId].includes(primaryId) ||
    (seat !== 'B' && seat !== 'C') || typeof nodeId !== 'string' || !nodeId) {
    throw new Error('Invalid standby record.')
  }
  return { ...record, primaryId, seat, nodeId }
}

export function matchesStandby(record: HAStandby, primary: HAPrimary, run: HADCS) {
  return record.primaryId === primary.id && record.serverId === primary.serverId &&
    record.seedId === primary.seedId && record.systemId === primary.systemId && record.dcsId === run.id &&
    record.workspaceId === run.workspaceId && record.manifestSha256 === run.manifestSha256 &&
    record.id !== run.trustId && run.members.some(m => m.seat === record.seat && m.nodeId === record.nodeId)
}

type Request = { primary: HAPrimary; run: HADCS; expiresAt: string; seat: HAStandby['seat'] } &
  ({ kind: 'start' } | { kind: 'verify' | 'stop'; record: HAStandby })

export function useStandbys(enabled: boolean) {
  const client = useQueryClient()
  const action = useMutation({
    retry: false, networkMode: 'always',
    mutationFn: async (request: Request) => {
      const { primary, run, seat, expiresAt, kind } = request
      if (primary.dcsId !== run.id || primary.serverId !== run.serverId ||
        (kind !== 'start' && (request.record.seat !== seat || !matchesStandby(request.record, primary, run)))) {
        throw new Error('Mismatched standby operation.')
      }
      if (kind === 'stop') {
        const result = await apiFetch<unknown>(path + '/' + request.record.id, { method: 'DELETE' })
        if (result !== undefined) throw new Error('Unexpected shutdown receipt.')
        return null
      }
      if (primary.state !== 'running' || !(Date.parse(expiresAt) > Date.now() + (kind === 'start' ? startMargin : 0))) {
        throw new Error('Check primary and certificate status.')
      }
      const url = kind === 'start' ? '/api/ha/servers/' + run.serverId + '/standbys/' + seat : path + '/' + request.record.id + '/verify'
      const record = readStandby(await apiFetch<HAStandby>(url, { method: 'POST' }))
      if (record.seat !== seat || record.state !== 'running' || !matchesStandby(record, primary, run) ||
        (kind === 'verify' && (record.id !== request.record.id || record.createdAt !== request.record.createdAt))) {
        throw new Error('Unexpected standby receipt.')
      }
      return { id: record.id, checked: Date.now() }
    },
    onSettled: () => client.invalidateQueries({ queryKey }),
  })
  const list = useQuery<HAStandby[] | null>({
    queryKey, enabled, gcTime: 0, staleTime: 0, retry: false,
    refetchInterval: query => query.state.data?.some(s => s.state === 'starting' || s.state === 'stopping') ? 5000 : false,
    queryFn: async ({ signal }): Promise<HAStandby[] | null> => {
      try {
        const { standbys } = await apiFetch<{ standbys: HAStandby[] }>(path, { signal })
        const records = standbys.map(readStandby).filter(s => s.state !== 'stopped')
        if (new Set(records.map(s => s.id)).size !== records.length ||
          new Set(records.map(s => s.serverId + s.seat)).size !== records.length) throw new Error('Duplicate standby status.')
        return records
      } catch (error) {
        if (error instanceof APIError && [404, 405].includes(error.status) && client.getQueryData(queryKey) == null) return null
        throw error
      }
    },
  })
  const switches = useSwitches(enabled)
  const writers = useWriters(enabled)
  const apps = useApps(enabled)
  const gateways = useGateways(enabled)
  return { list, action, switches, writers, apps, gateways }
}
