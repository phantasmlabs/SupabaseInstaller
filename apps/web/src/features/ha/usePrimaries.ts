import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { APIError, apiFetch } from '@/api/client'
import type { HADCS, HAPrimary, HASeed } from './types'
import { startMargin } from './useDCS'
import { matchesSeed } from './useSeeds'

const path = '/api/ha/primaries'
const queryKey = ['ha-preflight', 'primaries']

export function readPrimary(raw: HAPrimary): HAPrimary {
  const { id, serverId, seedId, dcsId, workspaceId, manifestSha256, systemId, state, createdAt, updatedAt } = raw
  const ids = [id, serverId, seedId, dcsId, workspaceId]
  if (ids.some(v => typeof v !== 'string' || !/^[0-9a-f]{32}$/.test(v)) || new Set(ids).size !== ids.length ||
    typeof manifestSha256 !== 'string' || !/^[0-9a-f]{64}$/.test(manifestSha256) ||
    typeof systemId !== 'string' || !/^[1-9][0-9]{0,19}$/.test(systemId) || BigInt(systemId) > 18446744073709551615n ||
    !['starting', 'running', 'stopping', 'stopped'].includes(state) ||
    typeof createdAt !== 'string' || typeof updatedAt !== 'string' || !(Date.parse(createdAt) <= Date.parse(updatedAt))) {
    throw new Error('Invalid Patroni record.')
  }
  return { id, serverId, seedId, dcsId, workspaceId, manifestSha256, systemId, state, createdAt, updatedAt }
}

export function matchesPrimary(primary: HAPrimary, run: HADCS, seed?: HASeed) {
  return seed?.state === 'initialized' && matchesSeed(seed, run) && primary.seedId === seed.id &&
    primary.id !== run.trustId && primary.seedId !== run.trustId &&
    primary.systemId === seed.systemId && primary.serverId === run.serverId && primary.dcsId === run.id &&
    primary.workspaceId === run.workspaceId && primary.manifestSha256 === run.manifestSha256
}

type Request = { seed: HASeed; run: HADCS; expiresAt: string } &
  ({ kind: 'start' } | { kind: 'verify' | 'stop'; primary: HAPrimary })

export function usePrimaries(enabled: boolean, clearOfflineCheck: () => void) {
  const client = useQueryClient()
  const action = useMutation({
    retry: false, networkMode: 'always',
    onMutate: clearOfflineCheck,
    mutationFn: async (request: Request) => {
      const { run, seed, expiresAt, kind } = request
      if (seed.state !== 'initialized' || !matchesSeed(seed, run) ||
        (kind !== 'start' && !matchesPrimary(request.primary, run, seed))) throw new Error('Mismatched Patroni operation.')
      if (kind === 'stop') {
        const result = await apiFetch<unknown>(path + '/' + request.primary.id, { method: 'DELETE' })
        if (result !== undefined) throw new Error('Unexpected Patroni shutdown receipt.')
        return null
      }
      if (!(Date.parse(expiresAt) > Date.now() + (kind === 'start' ? startMargin : 0))) throw new Error('Check certificate expiry.')
      const url = kind === 'start' ? '/api/ha/servers/' + run.serverId + '/primary' : path + '/' + request.primary.id + '/verify'
      const primary = readPrimary(await apiFetch<HAPrimary>(url, { method: 'POST' }))
      if (primary.state !== 'running' || !matchesPrimary(primary, run, seed) ||
        (kind === 'verify' && (primary.id !== request.primary.id || primary.createdAt !== request.primary.createdAt))) {
        throw new Error('Unexpected Patroni receipt.')
      }
      return { id: primary.id, checked: Date.now() }
    },
    onSettled: () => client.invalidateQueries({ queryKey }),
  })
  const list = useQuery<HAPrimary[] | null>({
    queryKey, enabled, gcTime: 0, retry: false, staleTime: 0,
    refetchInterval: query => query.state.data?.some(p => p.state === 'starting' || p.state === 'stopping') ? 5000 : false,
    queryFn: async ({ signal }): Promise<HAPrimary[] | null> => {
      try {
        const { primaries } = await apiFetch<{ primaries: HAPrimary[] }>(path, { signal })
        const records = primaries.map(readPrimary).filter(p => p.state !== 'stopped')
        if (new Set(records.map(r => r.id)).size !== records.length ||
          new Set(records.map(r => r.serverId)).size !== records.length) throw new Error('Duplicate Patroni status.')
        return records
      } catch (error) {
        if (error instanceof APIError && [404, 405].includes(error.status) && client.getQueryData(queryKey) == null) return null
        throw error
      }
    },
  })
  return { list, action }
}
