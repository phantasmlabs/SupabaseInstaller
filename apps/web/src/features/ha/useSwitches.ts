import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { startMargin } from './useDCS'
import { APIError, apiFetch } from '@/api/client'
import type { HAPrimary, HASwitch } from './types'

const queryKey = ['ha-preflight', 'switches']

function readSwitch(raw: HASwitch): HASwitch {
  const { id, serverId, primaryId, systemId, leader, target, state, createdAt, updatedAt } = raw
  const ids = [id, serverId, primaryId]
  if (ids.some(v => typeof v !== 'string' || !/^[0-9a-f]{32}$/.test(v)) || new Set(ids).size !== ids.length ||
    typeof systemId !== 'string' || !/^[1-9][0-9]{0,19}$/.test(systemId) || BigInt(systemId) > 18446744073709551615n ||
    ![leader, target].every(v => ['A', 'B', 'C'].includes(v)) ||
    !(state === 'switching' && (leader === 'A') !== (target === 'A') ||
      state === 'active' && leader === target && leader !== 'A' ||
      state === 'closed' && leader === 'A' && target === 'A') ||
    typeof createdAt !== 'string' || typeof updatedAt !== 'string' || !(Date.parse(createdAt) <= Date.parse(updatedAt))) {
    throw new Error('Invalid switchover status.')
  }
  return { id, serverId, primaryId, systemId, leader, target, state, createdAt, updatedAt }
}

export function matchesSwitch(record: HASwitch, primary: HAPrimary) {
  return record.serverId === primary.serverId && record.primaryId === primary.id && record.systemId === primary.systemId
}

type Request = { primary: HAPrimary; record?: HASwitch; target: HASwitch['target'] | 'verify'; expiresAt: string }

export function useSwitches(enabled: boolean) {
  const client = useQueryClient()
  const list = useQuery<HASwitch[] | null>({
    queryKey, enabled, gcTime: 0, staleTime: 0, retry: false,
    refetchInterval: query => query.state.data?.some(s => s.state === 'switching') ? 5000 : false,
    queryFn: async ({ signal }) => {
      try {
        const { switches } = await apiFetch<{ switches: HASwitch[] }>('/api/ha/switches', { signal })
        const records = switches.map(readSwitch)
        if (records.some(s => s.state === 'closed') ||
          new Set(records.map(s => s.serverId)).size !== records.length ||
          new Set(records.map(s => s.primaryId)).size !== records.length ||
          new Set(records.map(s => s.id)).size !== records.length) throw new Error('Unexpected switchover records.')
        return records
      } catch (error) {
        if (error instanceof APIError && [404, 405].includes(error.status) && client.getQueryData(queryKey) == null) return null
        throw error
      }
    },
  })
  const action = useMutation({
    retry: false, networkMode: 'always',
    mutationFn: async ({ primary, record, target, expiresAt }: Request) => {
      if (primary.state !== 'running' || !(Date.parse(expiresAt) > Date.now() + (record ? 0 : startMargin)) || (record && !matchesSwitch(record, primary)) ||
        !(record ? record.state === 'switching' ? target === record.target || target === record.leader : target === 'A' || target === 'verify'
          : target === 'B' || target === 'C')) throw new Error('Invalid switchover request.')
      const url = '/api/ha/primaries/' + primary.id + '/switch/' + target
      const result = readSwitch(await apiFetch<HASwitch>(url, { method: 'POST' }))
      const expected = target === 'verify' ? record?.leader : target
      if (!matchesSwitch(result, primary) || result.leader !== expected || result.state !== (expected === 'A' ? 'closed' : 'active') ||
        (record && record.id !== result.id)) throw new Error('Unexpected switchover receipt.')
      return result
    },
    onSettled: () => client.invalidateQueries({ queryKey }),
  })
  return { list, action }
}
