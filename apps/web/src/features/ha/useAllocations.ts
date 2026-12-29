import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { apiFetch } from '@/api/client'
import { reservationKeys, seats, type HAAllocation, type HAReservation, type HAStage, type Plan } from './types'
import { useServers } from './useServers'

const path = '/api/ha/allocations'
const itemPath = (id: string) => path + '/' + encodeURIComponent(id)
const digest = /^[0-9a-f]{64}$/
const identifier = /^[a-zA-Z0-9_-]+$/

function matchesPlan(members: HAStage['members'], plan: Plan) {
  return plan.sourceProjectId === '' && plan.recoveryPointId === '' &&
    Array.isArray(members) && members.length === seats.length &&
    seats.every((seat, i) => members[i].seat === seat && members[i].nodeId === plan.members[i].nodeId &&
      members[i].state === 'verified' && digest.test(members[i].sha256))
}

export function canAllocate(stage: HAStage, reservation: HAReservation, now: number) {
  return stage.state === 'staged' && stage.reservationId === reservation.id &&
    Date.parse(stage.expiresAt) > now && Date.parse(stage.expiresAt) === Date.parse(reservation.expiresAt) &&
    !reservation.report.recovery && matchesPlan(stage.members, reservation.plan)
}

function checkAllocation(item: HAAllocation) {
  const p = item?.plan
  if (!item?.id || !identifier.test(item.id) || !item.stageId || !identifier.test(item.stageId) ||
    item.state !== 'allocated' || !digest.test(item.configSha256) || !Number.isFinite(Date.parse(item.createdAt)) ||
    !item.scope || item.database?.scope !== item.scope || p?.mode !== 'ha' || p.members?.length !== seats.length ||
    !p.ingress || !p.budget || !Array.isArray(p.services) || p.services.some(s => s.replicas?.length !== seats.length) ||
    !matchesPlan(item.members, p)) {
    throw new Error('Unexpected allocation details. Refresh allocations to check the current state.')
  }
  return item
}

export function useAllocationList(enabled: boolean) {
  return useQuery({
    queryKey: reservationKeys.allocations, enabled, retry: false, gcTime: 0,
    queryFn: async ({ signal }) => {
      const data = await apiFetch<{ allocations: HAAllocation[] }>(path, { signal })
      return data.allocations.map(checkAllocation)
    },
  })
}

export function useAllocations(enabled: boolean) {
  const client = useQueryClient()
  const list = useAllocationList(enabled)
  // A failed response can follow a committed claim or a partially completed
  // cleanup. Reload the lease, files, claims and server identity together.
  const reconcile = () => Promise.all(Object.values(reservationKeys).map(queryKey => client.invalidateQueries({ queryKey })))
  const servers = useServers(enabled, reconcile)
  const create = useMutation({
    retry: false, networkMode: 'always',
    mutationFn: async ({ stage, reservation }: { stage: HAStage; reservation: HAReservation }) => {
      if (!canAllocate(stage, reservation, Date.now())) throw new Error('Check the reservation and staged files again.')
      const item = checkAllocation(await apiFetch<HAAllocation>(
        '/api/ha/stages/' + encodeURIComponent(stage.id) + '/allocate', { method: 'POST' }))
      if (item.stageId !== stage.id || item.id !== reservation.id || item.members.some((m, i) =>
        m.nodeId !== stage.members[i].nodeId || m.sha256 !== stage.members[i].sha256)) {
        throw new Error('The returned allocation does not match the staged configuration.')
      }
      return item
    },
    onSettled: reconcile,
  })
  const release = useMutation({
    retry: false, networkMode: 'always',
    mutationFn: async (id: string) => {
      const result = await apiFetch<unknown>(itemPath(id), { method: 'DELETE' })
      if (result !== undefined) throw new Error('Unexpected release response. Check the current allocation status.')
    },
    onSettled: reconcile,
  })
  const recheck = useMutation({
    retry: false, networkMode: 'always',
    mutationFn: async (item: HAAllocation) => {
      const checked = checkAllocation(await apiFetch<HAAllocation>(itemPath(item.id) + '/verify', { method: 'POST' }))
      if (checked.id !== item.id || checked.configSha256 !== item.configSha256) {
        throw new Error('The allocation ID or configuration digest changed. Refresh allocations and check again.')
      }
      return Date.now()
    },
  })
  const busy = create.isPending || release.isPending || recheck.isPending || servers.busy
  return { list, create, release, recheck, busy, servers, ready: list.isSuccess && list.fetchStatus === 'idle' && !busy }
}
