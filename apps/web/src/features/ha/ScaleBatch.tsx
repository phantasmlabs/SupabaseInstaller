import { useState } from 'react'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { APIError, apiFetch } from '@/api/client'
import { Button } from '@/components/ui/button'
import type { HAGateway, HAServer } from './types'

type Member = { seat: HAGateway['seat']; gateway: string; rest: number; functions: number }
type Batch = { edgeCount: number; seats: Member[] }
type Props = { server: HAServer; gateways: HAGateway[]; disabled: boolean }

export function ScaleBatch({ server, gateways, disabled }: Props) {
  const path = '/api/ha/servers/' + server.id + '/scale-batch'
  const client = useQueryClient()
  const [plan, setPlan] = useState<Batch>()
  const [resume, setResume] = useState(false)
  const [review, setReview] = useState(false)
  const [message, setMessage] = useState('')
  const limits = (seat: Member['seat']) => server.members.find(m => m.seat === seat)?.replicas
  const current = [...gateways].sort((a, b) => a.seat.localeCompare(b.seat)).map(g => ({
    seat: g.seat, gateway: g.id, rest: g.apps[0]?.rest, functions: g.apps[0]?.functions,
  }))
  const valid = (m: Member) => {
    const max = limits(m.seat)
    return !!max && /^[a-f0-9]{32}$/.test(m.gateway) &&
      Number.isInteger(m.rest) && m.rest >= 1 && m.rest <= max.postgrest &&
      Number.isInteger(m.functions) && m.functions >= 1 && m.functions <= max.functions
  }
  const load = useMutation({
    retry: false,
    mutationFn: async () => {
      const { pending, edgeCount } = await apiFetch<{ pending: Batch | null; edgeCount: number }>(path)
      if (![1, 2].includes(edgeCount) || (pending && pending.edgeCount !== edgeCount)) {
        throw new Error('Check the managed edge configuration before scaling.')
      }
      const seats = pending ? pending.seats : current
      if (!pending && gateways.some(g => !g.localOnly || g.state !== 'running' || g.apps.length !== 1 || g.apps[0].seat !== g.seat)) {
        throw new Error('Check local gateways before scaling.')
      }
      if (!Array.isArray(seats) || !['AB', 'AC', 'BC', 'ABC'].includes(seats.map(m => m.seat).join('')) ||
        !seats.every(valid) || new Set(seats.map(m => m.gateway)).size !== seats.length) {
        throw new Error('Refresh the application seats and check the saved batch.')
      }
      return { seats, edgeCount, resume: !!pending }
    },
    onSuccess: data => {
      setPlan({ seats: data.seats, edgeCount: data.edgeCount })
      setResume(data.resume)
      setReview(data.resume)
    },
    onError: e => setMessage(e instanceof APIError ? 'Could not read the saved batch. Refresh apps and retry.' : e.message),
  })
  const apply = useMutation({
    mutationKey: ['ha-scale', server.id], retry: false, networkMode: 'always',
    mutationFn: async (target: Batch) => {
      const result = await apiFetch<unknown>(path, { method: 'POST', body: JSON.stringify(target) })
      if (result !== undefined) throw new Error('Unexpected scale response')
    },
    onSuccess: () => setMessage('Replica targets verified.'),
    onError: e => setMessage(e instanceof APIError && e.code === 'HA_SCALE_CAPACITY'
      ? 'The remaining seats would fall below the service minimum. Review replica targets.'
      : 'Scaling unconfirmed. A seat may remain isolated. Reopen the batch to check for a saved operation.'),
    onSettled: async () => {
      setPlan(undefined)
      await Promise.all(['apps', 'gateways'].map(resource => client.invalidateQueries({ queryKey: ['ha-preflight', resource] })))
    },
  })
  const busy = disabled || load.isPending || apply.isPending
  const changed = plan?.seats.some((m, i) => m.rest !== current[i]?.rest || m.functions !== current[i]?.functions)
  const stale = !resume && plan && (plan.seats.length !== current.length || plan.seats.some((m, i) => m.gateway !== current[i]?.gateway))
  return <div className="space-y-2 text-sm">
    {!plan && <Button size="sm" variant="outline" disabled={busy} onClick={() => { setMessage(''); load.mutate() }}>
      {apply.isPending ? 'Scaling seats…' : load.isPending ? 'Checking seats…' : 'Scale running replicas'}
    </Button>}
    {message && <p role="status">{message}</p>}
    {plan && <fieldset className="space-y-2" disabled={busy}>
      <legend className="font-medium">{resume ? 'Resume saved batch' : review ? 'Review replica targets' : 'Set replica targets'}</legend>
      <p>Drain one seat at a time through {plan.edgeCount} managed {plan.edgeCount === 1 ? 'edge' : 'edges'}. Each replacement must pass checks before traffic returns.</p>
      {plan.seats.map((m, i) => <div className="flex flex-wrap items-center gap-3" key={m.seat}>
        <strong>Seat {m.seat}</strong>
        {(['rest', 'functions'] as const).map(k => {
          const label = k === 'rest' ? 'PostgREST' : 'Functions'
          const max = limits(m.seat)![k === 'rest' ? 'postgrest' : 'functions']
          const before = current.find(c => c.seat === m.seat)?.[k]
          return <label key={k}>{label} {before ?? 'offline'} → {review ? m[k] :
            <select aria-label={label + ' target ' + m.seat} className="rounded border bg-background p-1" value={m[k]}
              onChange={e => setPlan({ ...plan, seats: plan.seats.map((row, j) => j === i ? { ...row, [k]: Number(e.target.value) } : row) })}>
              {Array.from({ length: max }, (_, n) => <option key={n}>{n + 1}</option>)}
            </select>}</label>
        })}
      </div>)}
      {stale && <p role="alert">Gateways changed. Close and reopen the batch.</p>}
      <div className="flex gap-2">
        <Button size="sm" variant="outline" onClick={() => setPlan(undefined)}>Close</Button>
        <Button size="sm" disabled={busy || stale || (!resume && !changed)}
          onClick={() => review ? apply.mutate(plan) : setReview(true)}>
          {apply.isPending ? 'Scaling seats…' : resume ? 'Resume scaling' : review ? 'Start scaling' : 'Review scaling'}
        </Button>
      </div>
    </fieldset>}
  </div>
}
