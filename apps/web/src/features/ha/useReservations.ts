import { startMargin } from './useDCS'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { useEffect, useState } from 'react'
import { apiFetch } from '@/api/client'
import { sameCounts, seatAllocation } from './seats'
import { useAllocations } from './useAllocations'
import { useStages } from './useStages'
import { reservationKeys, seats, type HAReservation, type Plan, type Report, type ReservationVerification } from './types'

const path = '/api/ha/reservations'
const queryKey = reservationKeys.reservations
const itemPath = (id: string) => path + '/' + encodeURIComponent(id)

export function checkPreview(report: Report) {
  if (report?.deploymentAllowed !== false || !report.releaseBlockers?.length || !Array.isArray(report.issues)) {
    throw new Error('Unexpected release status. Refresh the inventory and try again.')
  }
  return report
}

export function canReserve(plan: Plan, report: Report) {
  // Match the Manager's admission rules. A fresh project is the only
  // case where missing recovery evidence is expected.
  if (report.members.length !== seats.length || report.members.some((member, index) =>
    !member.usable || member.id !== plan.members[index].nodeId || member.generation !== plan.members[index].generation)) {
    return false
  }
  if (plan.sourceProjectId === '' && plan.recoveryPointId === '') {
    return !report.recovery && report.issues.length === 1 && report.issues[0].code === 'recovery_missing'
  }
  return Boolean(plan.sourceProjectId && plan.recoveryPointId && report.issues.length === 0 &&
    report.recovery?.backupId === plan.recoveryPointId)
}

function checkReservation(item: HAReservation) {
  checkPreview(item.report)
  if (!item.id || item.plan?.mode !== 'ha' || item.plan.members?.length !== seats.length ||
    !Array.isArray(item.plan.services) || !item.plan.ingress || !item.plan.budget ||
    !Number.isFinite(Date.parse(item.expiresAt)) || !Number.isFinite(Date.parse(item.createdAt)) ||
    !canReserve(item.plan, item.report)) {
    throw new Error('Unexpected reservation details. Refresh the list and try again.')
  }
  return item
}

export async function verifyReservation(item: HAReservation) {
  const result = await apiFetch<ReservationVerification>(itemPath(item.id) + '/verify', { method: 'POST' })
  checkPreview(result.report)
  // Never attribute another seat's result to this node or accept a partial success.
  if (typeof result.verified !== 'boolean' || !Array.isArray(result.members)) {
    throw new Error('Incomplete verification. Refresh the list and try again.')
  }
  const checkedSeats = new Set<string>()
  for (const m of result.members) {
    const index = seats.indexOf(m.seat)
    if (index < 0 || item.plan.members[index].nodeId !== m.nodeId || checkedSeats.has(m.seat)) {
      throw new Error('The verification does not match this reservation. Refresh the list and try again.')
    }
    const expected = seatAllocation(item.plan, index)
    if (m.verified && (!sameCounts(m.ports, expected.ports) || !sameCounts(m.services, expected.services))) {
      throw new Error('The verified allocation changed. Refresh the list and try again.')
    }
    checkedSeats.add(m.seat)
  }
  if (result.verified && (checkedSeats.size !== seats.length || result.members.some(m => m.verified !== true) ||
    !canReserve(item.plan, result.report))) {
    throw new Error('Incomplete verification. Refresh the list and try again.')
  }
  return result
}

export function useReservations(enabled: boolean, initiallyOpen = false) {
  const client = useQueryClient()
  const [open, changeOpen] = useState(initiallyOpen)
  const [selected, setSelected] = useState('')
  const [now, setNow] = useState(Date.now)
  const allocations = useAllocations(enabled && open)
  const stages = useStages(enabled && open, allocations.busy)
  function setOpen(value: boolean) {
    if (value) setNow(Date.now())
    changeOpen(value)
  }
  // Fetch only on explicit inspection or reservation. Ordinary preflight
  // and standalone sessions must not probe additional endpoints.
  const list = useQuery({
    queryKey,
    queryFn: async ({ signal }) => {
      const data = await apiFetch<{ reservations: HAReservation[] }>(path, { signal })
      return data.reservations.map(checkReservation)
    },
    enabled: enabled && open, retry: false, gcTime: 0,
  })
  // Once an allocation consumes the lease, a stale reservation response
  // must not expose the old staging or release actions.
  const active = (list.isSuccess ? list.data : []).filter(r => Date.parse(r.expiresAt) > now &&
    !allocations.list.data?.some(a => a.id === r.id))
  const certificates = open ? allocations.servers.trust.list.data?.filter(r => 'expiresAt' in r) ?? [] : []
  const deadlines = [...active, ...stages.active, ...certificates].map(item => Date.parse(item.expiresAt))
  for (const cert of certificates) deadlines.push(Date.parse(cert.expiresAt) - startMargin)
  const nextExpiry = deadlines.reduce((first, expiry) => {
    return expiry > now ? Math.min(first, expiry) : first
  }, Infinity)
  useEffect(() => {
    if (!Number.isFinite(nextExpiry)) return
    const timer = window.setTimeout(() => setNow(Date.now()), Math.min(900_000, Math.max(0, nextExpiry - Date.now())))
    return () => window.clearTimeout(timer)
  }, [nextExpiry, now])

  const reserve = useMutation({
    networkMode: 'always', retry: false,
    mutationFn: async (plan: Plan) => checkReservation(await apiFetch<HAReservation>(path, {
      method: 'POST', body: JSON.stringify(plan),
    })),
    onSuccess: async item => {
      await client.cancelQueries({ queryKey })
      client.setQueryData<HAReservation[]>(queryKey, old => [item, ...(old ?? []).filter(r => r.id !== item.id)])
      setSelected(item.id)
      setOpen(true)
    },
  })
  const release = useMutation({
    networkMode: 'always', retry: false,
    mutationFn: (id: string) => apiFetch<void>(itemPath(id), { method: 'DELETE' }),
    onError: stages.reconcile,
    onSuccess: async (_, id) => {
      await client.cancelQueries({ queryKey })
      client.setQueryData<HAReservation[]>(queryKey, old => old?.filter(r => r.id !== id))
      setSelected(current => current === id ? '' : current)
      if (reserve.data?.id === id) reserve.reset()
    },
  })
  return { open, setOpen, selected, setSelected, list, active, reserve, release, stages, allocations, now }
}

export type Reservations = ReturnType<typeof useReservations>
