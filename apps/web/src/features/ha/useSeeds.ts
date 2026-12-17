import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { APIError, apiFetch } from '@/api/client'
import type { HADCS, HASeed } from './types'
import { startMargin } from './useDCS'

const queryKey = ['ha-preflight', 'seeds']

function readSeed(raw: HASeed): HASeed {
  const { id, serverId, dcsId, workspaceId, manifestSha256, state, createdAt, updatedAt, systemId = '' } = raw
  const ids = [id, serverId, dcsId, workspaceId]
  // The PostgreSQL system identifier is an unsigned 64-bit decimal string.
  // Never round-trip through a JS number or cache unrecognized fields.
  if (ids.some(v => typeof v !== 'string' || !/^[0-9a-f]{32}$/.test(v)) || new Set(ids).size !== ids.length ||
    typeof manifestSha256 !== 'string' || !/^[0-9a-f]{64}$/.test(manifestSha256) ||
    !(Date.parse(createdAt) <= Date.parse(updatedAt)) || typeof systemId !== 'string' ||
    (state === 'initializing' ? systemId !== '' : state !== 'initialized' ||
      !/^[1-9][0-9]{0,19}$/.test(systemId) || BigInt(systemId) > 18446744073709551615n)) {
    throw new Error('Invalid PostgreSQL initialization record.')
  }
  return { id, serverId, dcsId, workspaceId, manifestSha256, state, createdAt, updatedAt, systemId }
}

// Restarting etcd creates a new operation, but the seed stays bound to
// the same Server and persistent workspace across those restarts.
export function matchesSeed(seed: HASeed, run: HADCS) {
  return run.state === 'running' && seed.serverId === run.serverId &&
    seed.workspaceId === run.workspaceId && seed.manifestSha256 === run.manifestSha256
}

type SeedAction = { run: HADCS; previous?: HASeed; expiresAt: string }

export function useSeeds(enabled: boolean) {
  const client = useQueryClient()
  const action = useMutation({
    retry: false, networkMode: 'always',
    mutationFn: async ({ run, previous, expiresAt }: SeedAction) => {
      const verify = previous?.state === 'initialized'
      if (run.state !== 'running' || (previous && !matchesSeed(previous, run)) ||
        Date.parse(expiresAt) <= Date.now() + (verify ? 0 : startMargin)) throw new Error('Refresh etcd status.')
      const path = '/api/ha/servers/' + encodeURIComponent(run.serverId) + '/seed' + (verify ? '/verify' : '')
      const seed = readSeed(await apiFetch<HASeed>(path, { method: 'POST' }))
      if (seed.state !== 'initialized' || !matchesSeed(seed, run) ||
        (previous ? previous.id !== seed.id || previous.dcsId !== seed.dcsId || previous.createdAt !== seed.createdAt ||
          (verify && previous.systemId !== seed.systemId) : seed.dcsId !== run.id)) {
        throw new Error('PostgreSQL identity changed.')
      }
      return { seed, checked: Date.now() }
    },
    onSettled: () => client.invalidateQueries({ queryKey }),
  })
  const list = useQuery({
    queryKey, enabled, gcTime: 0, retry: false, staleTime: 0,
    queryFn: async ({ signal }) => {
      try {
        const { seeds } = await apiFetch<{ seeds: HASeed[] }>('/api/ha/seeds', { signal })
        const records = seeds.map(readSeed)
        if (new Set(records.map(r => r.serverId)).size !== records.length ||
          new Set(records.map(r => r.id)).size !== records.length) throw new Error('Duplicate PostgreSQL initialization.')
        return records
      } catch (error) {
        if (error instanceof APIError && [404, 405].includes(error.status) && client.getQueryData(queryKey) == null) return null
        throw error
      }
    },
  })
  return { action, list }
}
