import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { APIError, apiFetch } from '@/api/client'
import { seats, type HADCS, type HAServer, type HATrust, type HAWorkspace } from './types'
import { matchesServer } from './useServerFiles'

const path = '/api/ha/dcs'
const queryKey = ['ha-preflight', 'dcs']
export const startMargin = 10 * 60_000

export type DCSInputs = { server: HAServer; trust: HATrust; workspace: HAWorkspace }
type Request = DCSInputs & ({ kind: 'start' } | { kind: 'verify' | 'stop'; run: HADCS })

function readRun(raw: HADCS): HADCS {
  const { id, serverId, workspaceId, trustId, manifestSha256, state, createdAt, updatedAt } = raw
  const identifiers = [id, serverId, workspaceId, trustId]
  const members = raw.members.map(({ seat, nodeId, state }) => ({ seat, nodeId, state }))
    .sort((a, b) => a.seat.localeCompare(b.seat))
  if (identifiers.some(v => typeof v !== 'string' || !/^[a-f0-9]{32}$/.test(v)) || new Set(identifiers).size !== 4 ||
    !/^[a-f0-9]{64}$/.test(manifestSha256) || !['starting', 'running', 'stopping'].includes(state) ||
    !(Date.parse(createdAt) <= Date.parse(updatedAt)) || members.length !== seats.length ||
    members.some((m, i) => m.seat !== seats[i] || !m.nodeId || !['pending', 'started', 'stopped'].includes(m.state) ||
      (state === 'running' && m.state !== 'started') || (state === 'starting' && m.state === 'stopped'))) {
    throw new Error('Unexpected etcd status.')
  }
  return { id, serverId, workspaceId, trustId, manifestSha256, state, createdAt, updatedAt, members }
}

export function matchesInputs(run: HADCS, { server, trust, workspace }: DCSInputs) {
  return run.serverId === server.id && run.manifestSha256 === server.manifestSha256 &&
    run.trustId === trust.id && run.workspaceId === workspace.id &&
    run.members.every((m, i) => m.nodeId === server.members[i].nodeId)
}

export function useDCS(enabled: boolean) {
  const client = useQueryClient()
  const action = useMutation({
    retry: false, networkMode: 'always',
    mutationFn: async (request: Request) => {
      const { server, trust, workspace, kind } = request
      if (!matchesServer(workspace, server) || !matchesServer(trust, server) ||
        (kind !== 'start' && !matchesInputs(request.run, request))) throw new Error('Mismatched etcd operation.')
      if (kind === 'stop') {
        const result = await apiFetch<unknown>(path + '/' + request.run.id, { method: 'DELETE' })
        if (result !== undefined) throw new Error('Unexpected stop response.')
        return
      }
      if (trust.state !== 'installed' || workspace.state !== 'ready' ||
        Date.parse(trust.expiresAt) <= Date.now() + (kind === 'start' ? startMargin : 0)) {
        throw new Error('Check workspace and certificate status.')
      }
      const url = kind === 'start' ? '/api/ha/servers/' + server.id + '/dcs' : path + '/' + request.run.id + '/verify'
      const run = readRun(await apiFetch<HADCS>(url, { method: 'POST' }))
      if (run.state !== 'running' || !matchesInputs(run, request) ||
        (kind === 'verify' && (run.id !== request.run.id || run.createdAt !== request.run.createdAt))) {
        throw new Error('Unexpected etcd receipt.')
      }
      return { id: run.id, checked: Date.now() }
    },
    onSettled: () => client.invalidateQueries({ queryKey }),
  })
  const list = useQuery({
    queryKey, enabled, gcTime: 0, retry: false, staleTime: 0,
    refetchInterval: action.isPending && action.variables.kind !== 'verify' ? 1500 : false,
    queryFn: async ({ signal }) => {
      try {
        const { dcs } = await apiFetch<{ dcs: HADCS[] }>(path, { signal })
        const records = dcs.map(readRun)
        if (new Set(records.map(r => r.id)).size !== records.length || new Set(records.map(r => r.serverId)).size !== records.length) {
          throw new Error('Duplicate etcd status.')
        }
        return records
      } catch (error) {
        if (error instanceof APIError && [404, 405].includes(error.status) && client.getQueryData(queryKey) == null) return null
        throw error
      }
    },
  })
  function refresh() {
    action.reset()
    if (enabled) void list.refetch()
  }
  return { action, list, refresh }
}
