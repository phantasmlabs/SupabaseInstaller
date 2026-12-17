import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { apiFetch } from '@/api/client'
import { reservationKeys, seats, type HAReservation, type HAStage } from './types'

const path = '/api/ha/stages'
const queryKey = reservationKeys.stages

function checkStage(stage: HAStage) {
  if (!stage?.id || !/^[a-zA-Z0-9_-]+$/.test(stage.id) || !stage.reservationId || !['staging', 'staged', 'discarding', 'discarded'].includes(stage.state) ||
    !Number.isFinite(Date.parse(stage.expiresAt)) || !Array.isArray(stage.members) ||
    stage.members.length !== seats.length || !seats.every(seat => stage.members.some(m =>
      m.seat === seat && m.nodeId && ['pending', 'staged', 'verified', 'discarded'].includes(m.state)))) {
    throw new Error('Unexpected configuration status. Refresh stages to check the current state.')
  }
  return stage
}

export function useStages(enabled: boolean, allocating: boolean) {
  const client = useQueryClient()
  const list = useQuery({
    queryKey, enabled, retry: false, gcTime: 0,
    queryFn: async ({ signal }) => {
      const data = await apiFetch<{ stages: HAStage[] }>(path, { signal })
      // Expiration ends a reservation, but does not prove that all three
      // Agents have removed the files. Keep those records independently.
      return data.stages.map(checkStage).filter(item => item.state !== 'discarded')
    },
  })
  const active = list.data ?? []
  // Failed writes can still leave cleanup in progress. Reconcile with the
  // Manager before offering another write, even after a lost response.
  const reconcile = () => client.invalidateQueries({ queryKey })
  const create = useMutation({
    retry: false, networkMode: 'always',
    mutationFn: async (item: HAReservation) => {
      if (Date.parse(item.expiresAt) <= Date.now()) throw new Error('Reservation expired. Reserve the plan again.')
      const stage = checkStage(await apiFetch<HAStage>(
        '/api/ha/reservations/' + encodeURIComponent(item.id) + '/stage', { method: 'POST' }))
      if (stage.reservationId !== item.id || stage.state !== 'staged' ||
        stage.members.some(m => item.plan.members[seats.indexOf(m.seat)].nodeId !== m.nodeId)) {
        throw new Error('The staged configuration does not match this reservation. Check cleanup status.')
      }
      return stage
    },
    onSuccess: async stage => {
      await client.cancelQueries({ queryKey })
      client.setQueryData<HAStage[]>(queryKey, old => [stage, ...(old ?? []).filter(s => s.id !== stage.id)])
    },
    onError: reconcile,
  })
  const discard = useMutation({
    retry: false, networkMode: 'always',
    mutationFn: (id: string) => apiFetch<void>(path + '/' + encodeURIComponent(id), { method: 'DELETE' }),
    onSuccess: async (_, id) => {
      await client.cancelQueries({ queryKey })
      client.setQueryData<HAStage[]>(queryKey, old => old?.filter(stage => stage.id !== id))
    },
    onError: reconcile,
  })
  const recheck = useMutation({
    retry: false, networkMode: 'always',
    mutationFn: async (stage: HAStage) => {
      const checked = checkStage(await apiFetch<HAStage>(
        path + '/' + encodeURIComponent(stage.id) + '/verify', { method: 'POST' }))
      if (checked.id !== stage.id || checked.state !== 'staged' || checked.reservationId !== stage.reservationId ||
        checked.expiresAt !== stage.expiresAt || Date.parse(checked.expiresAt) <= Date.now() ||
        checked.members.some(m => m.state !== 'verified' || !/^[0-9a-f]{64}$/.test(m.sha256) ||
          !stage.members.some(old => old.seat === m.seat && old.nodeId === m.nodeId && old.sha256 === m.sha256))) {
        throw new Error('The files could not be confirmed for this staging attempt.')
      }
      return Date.now()
    },
    onError: reconcile,
  })
  const busy = create.isPending || discard.isPending || recheck.isPending || allocating
  return { list, active, create, discard, recheck, busy, reconcile, ready: list.isSuccess && list.fetchStatus === 'idle' && !busy }
}

export type Stages = ReturnType<typeof useStages>
