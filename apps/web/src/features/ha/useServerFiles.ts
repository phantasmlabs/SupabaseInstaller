import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { APIError, apiFetch } from '@/api/client'
import { seats, type HAServer, type HATrust, type HAWorkspace } from './types'

const operations = {
  trust: { create: 'trust', pending: 'installing', complete: 'installed' },
  workspaces: { create: 'workspace', pending: 'preparing', complete: 'ready' },
} as const
type Collection = keyof typeof operations
export type FileStatus = HATrust | HAWorkspace
const digest = /^[0-9a-f]{64}$/
const identifier = /^[0-9a-f]{32}$/

export function readStatus(collection: Collection, raw: FileStatus): FileStatus {
  const { id, serverId, manifestSha256, state, createdAt, updatedAt } = raw
  const { pending, complete } = operations[collection]
  // Only public status belongs in the cache. Never retain file contents or paths.
  const members = raw.members.map(({ seat, nodeId, state, sha256 }) => ({ seat, nodeId, state, sha256 }))
    .sort((a, b) => a.seat.localeCompare(b.seat))
  if (typeof id !== 'string' || !identifier.test(id) || typeof serverId !== 'string' || !identifier.test(serverId) ||
    id === serverId || !digest.test(manifestSha256) ||
    (state !== pending && state !== complete && state !== 'removing') ||
    [createdAt, updatedAt].some(t => !Number.isFinite(Date.parse(t))) ||
    members.length !== seats.length || members.some((m, i) => m.seat !== seats[i] || !m.nodeId || !digest.test(m.sha256) ||
      !['pending', 'verified', 'removed'].includes(m.state) || (state === complete && m.state !== 'verified') ||
      (state === pending && m.state === 'removed'))) {
    throw new Error('Unexpected node file status.')
  }
  const result = { id, serverId, manifestSha256, createdAt, updatedAt, members }
  if (collection === 'trust' && 'expiresAt' in raw && Number.isFinite(Date.parse(raw.expiresAt))) {
    return { ...result, state: raw.state, expiresAt: raw.expiresAt }
  }
  if (collection === 'workspaces' && !('expiresAt' in raw)) return { ...result, state: raw.state }
  throw new Error('Unexpected node file expiry.')
}

export function matchesServer(record: FileStatus, server: HAServer) {
  return server.state === 'prepared' && record.serverId === server.id && record.manifestSha256 === server.manifestSha256 &&
    record.members.every((m, index) => m.nodeId === server.members[index].nodeId)
}

export function sameFiles(record: FileStatus, previous: FileStatus) {
  return record.id === previous.id && record.serverId === previous.serverId && record.manifestSha256 === previous.manifestSha256 &&
    record.createdAt === previous.createdAt &&
    ('expiresAt' in record ? record.expiresAt : undefined) === ('expiresAt' in previous ? previous.expiresAt : undefined) &&
    record.members.every((m, i) => m.nodeId === previous.members[i].nodeId && m.sha256 === previous.members[i].sha256)
}

type FileAction =
  | { kind: 'create'; server: HAServer }
  | { kind: 'verify' | 'remove'; server: HAServer; record: FileStatus }

export function useServerFiles(collection: Collection, enabled: boolean) {
  const client = useQueryClient()
  const queryKey = ['ha-preflight', collection]
  const path = '/api/ha/' + collection
  const { create, complete } = operations[collection]
  const action = useMutation({
    retry: false, networkMode: 'always',
    mutationFn: async (request: FileAction) => {
      const { kind, server } = request
      const url = kind === 'create' ? '/api/ha/servers/' + encodeURIComponent(server.id) + '/' + create
        : path + '/' + encodeURIComponent(request.record.id)
      if (kind === 'remove') {
        const response = await apiFetch<unknown>(url, { method: 'DELETE' })
        if (response !== undefined) throw new Error('Unexpected file removal response.')
        return
      }
      const record = readStatus(collection, await apiFetch<FileStatus>(url + (kind === 'verify' ? '/verify' : ''), { method: 'POST' }))
      if (!matchesServer(record, server) || record.state !== complete ||
        ('expiresAt' in record && Date.parse(record.expiresAt) <= Date.now()) ||
        (kind === 'verify' && !sameFiles(record, request.record))) {
        throw new Error('The files could not be confirmed for this server.')
      }
      return Date.now()
    },
    // A lost response can leave files on any subset of Agents, even after a failed install.
    onSettled: () => client.invalidateQueries({ queryKey }),
  })
  const list = useQuery({
    queryKey, enabled, retry: false, gcTime: 0, staleTime: 0,
    refetchInterval: action.isPending && action.variables.kind !== 'verify' ? 1500 : false,
    queryFn: async ({ signal }) => {
      try {
        const response = await apiFetch<Partial<Record<Collection, FileStatus[]>>>(path, { signal })
        const entries = response[collection]
        if (!Array.isArray(entries)) throw new Error('Missing file status.')
        const records = entries.map(raw => readStatus(collection, raw))
        if (new Set(records.map(r => r.id)).size !== records.length || new Set(records.map(r => r.serverId)).size !== records.length) {
          throw new Error('Duplicate file status.')
        }
        return records
      } catch (error) {
        // Older Managers can retire servers without this endpoint. Once the
        // endpoint has worked, a missing route can never prove cleanup.
        if (error instanceof APIError && [404, 405].includes(error.status) && client.getQueryData(queryKey) == null) return null
        throw error
      }
    },
  })
  function refresh() {
    action.reset()
    if (enabled) void list.refetch()
  }
  return { collection, list, action, refresh, ready: enabled && list.isSuccess && list.fetchStatus === 'idle' && !action.isPending }
}

export type ServerFiles = ReturnType<typeof useServerFiles>
