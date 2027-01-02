import { ConfirmAction } from '@/components/app/ConfirmAction'
import { useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { apiFetch } from '@/api/client'
import { sessionQueryOptions } from '@/api/session'
import { Button } from '@/components/ui/button'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Input } from '@/components/ui/input'

interface Capacity {
  templates?: { label: string; region: string; zone: string; instanceType: string; vSwitchId: string;
    imageId: string; securityGroupId: string; systemDiskGiB: number; maxHourlyCents: number }[]
  template: string
  currency: 'CNY' | 'USD'
  application: string
  namespace: string
  revision: number
  operation: string
  paused: boolean
  cloud: boolean
  purchases: boolean
  minNodes: number
  maxNodes: number
  ceiling: number
  monthly: number
  monthlyCeiling: number
  month: string
  reserved: number
  pending: string
  workers: number
  region: string
  instanceType: string
  signal: string
  nextReservation: number
  events: { at: number; action: string }[]
}

const endpoint = '/api/host/compute'
const queryKey = ['host-compute']
function TemplatePicker({data, busy, save}: {data: Capacity; busy: boolean; save: (template: string) => void}) {
  const [selected, select] = useState(data.template)
  const item = data.templates?.find(t => t.label === selected)
  if (!item) return null
  const locked = !data.paused || data.workers > 0 || !!data.pending || !data.purchases
  return <fieldset className="space-y-2 rounded-md border p-3">
    <legend className="px-1 font-medium">Approved ECS configuration</legend>
    <label>Resource template
      <select disabled={locked || busy} className="mx-2 rounded border bg-background p-1" value={selected} onChange={e => select(e.target.value)}>
        {data.templates?.map(t => <option key={t.label} value={t.label}>{t.label} · {t.zone} · {t.instanceType}</option>)}
      </select>
    </label>
    <p>{item.region} · {item.systemDiskGiB} GiB · {data.currency} {(item.maxHourlyCents / 100).toFixed(2)}/hour maximum</p>
    <p>Image {item.imageId} · Switch {item.vSwitchId} · Security group {item.securityGroupId}</p>
    {locked && <p>Changes require purchase authorization, paused scaling, no pending operations and no managed workers.</p>}
    <Button type="button" disabled={busy || locked || selected === data.template} onClick={() => save(selected)}>Apply template</Button>
  </fieldset>
}

export function useComputePolicy(enabled: boolean) {
  return useQuery({
    queryKey, enabled, retry: false, refetchInterval: 15000, gcTime: 0,
    queryFn: ({ signal }) => apiFetch<Capacity>(endpoint, { signal }),
  })
}

export function ComputePanel({ target }: { target?: string } = {}) {
  const enabled = useQuery({ ...sessionQueryOptions(), enabled: false }).data?.compute === true
  const client = useQueryClient()
  const query = useComputePolicy(enabled)
  const change = useMutation({
    mutationFn: (payload: object) => apiFetch<Capacity>(endpoint, { method: 'POST', body: JSON.stringify(payload) }),
    onMutate: () => client.cancelQueries({ queryKey }),
    onSuccess: data => client.setQueryData(queryKey, data),
    onError: () => client.invalidateQueries({ queryKey }),
  })
  if (!enabled) return null
  const data = query.data
  if (target && data && workloadKey(data) !== target) return <p role="alert">Scaling target changed. Reopen Projects.</p>
  const money = (cents: number) => (data?.currency === 'USD' ? '$' : '¥') + (cents / 100).toFixed(2)
  const busy = change.isPending || query.isError
  return <Card>
    <CardHeader className="flex flex-row items-center justify-between">
      <CardTitle>Compute scaling</CardTitle>
      <Button variant="outline" disabled={query.isFetching || change.isPending} onClick={() => query.refetch()}>Refresh</Button>
    </CardHeader>
    <CardContent className="space-y-3 text-sm">
      {query.isError ? <p role="alert">Controller unavailable. Refresh to check its current state.</p> :
        !data ? <p>Loading compute policy…</p> : <>
          <p>{data.namespace} / {data.application} · {data.paused ? 'Paused' : 'Running'} · {data.workers} managed ECS workers
            {data.pending && ' · Pending: ' + data.pending}</p>
          <p>{data.purchases ? 'ECS authorized on host' : 'Existing nodes only'} · Pausing does not stop billing or application scaling.</p>
          {data.region && <p>{data.region} · {data.instanceType} · Demand: {data.signal} · Next worker reservation: {money(data.nextReservation)}</p>}
          <TemplatePicker key={"template-" + data.operation + data.revision} data={data} busy={busy}
            save={template => change.mutate({action:'template', template, operation:data.operation, revision:data.revision})} />
          <form className="flex flex-wrap items-end gap-3" key={data.operation + data.revision}
            onSubmit={event => {
              event.preventDefault()
              const values = new FormData(event.currentTarget)
              change.mutate({ operation: data.operation, revision: data.revision, action: 'limits',
                maxNodes: Number(values.get('maxNodes')), monthly: Math.round(Number(values.get('monthly')) * 100) })
            }}>
            <label>Node limit ({data.minNodes}–{data.ceiling})
              <Input name="maxNodes" type="number" min={data.minNodes} max={data.ceiling} defaultValue={data.maxNodes} required />
            </label>
            {data.cloud && <label>Monthly limit ({data.currency || 'CNY'})
              <Input name="monthly" type="number" min={0} step="0.01" max={data.monthlyCeiling / 100} defaultValue={data.monthly / 100} required />
            </label>}
            <Button type="submit" disabled={busy || Boolean(data.pending)}>Save limits</Button>
            <Button type="button" variant="outline" disabled={busy} onClick={() =>
              change.mutate({ action: data.paused ? 'resume' : 'pause', operation: data.operation, revision: data.revision })
            }>{data.paused ? 'Resume scaling' : 'Pause scaling'}</Button>
            {data.purchases && <ConfirmAction key={JSON.stringify([data.operation, data.revision, workloadKey(data)])}
              label="Revoke purchases" title="Revoke new ECS purchases for this controller?"
              description={`${data.namespace} / ${data.application} · Existing instances remain billable. This cannot be undone in Manager.`}
              confirm="Revoke authorization" disabled={busy}
              onConfirm={() => change.mutate({ action: 'revoke', operation: data.operation, revision: data.revision })} />}
          </form>
          {data.cloud && <p>{data.month || 'Current month'} · Reserved {money(data.reserved)} · Host budget ceiling {money(data.monthlyCeiling)}. Limits apply to new allocations.</p>}
          {data.events.length > 0 && <details><summary>Recent controller events</summary>
            {data.events.slice().reverse().map((event, index) => <p key={index}>{new Date(event.at * 1000).toLocaleString()} · {event.action}</p>)}
          </details>}
        </>}
      {change.isError && <p role="alert">Change not confirmed. Refresh before retrying.</p>}
      {change.isSuccess && <p role="status">Policy updated.</p>}
    </CardContent>
  </Card>
}

export function workloadKey(workload: { namespace: string; application: string }) {
  return workload.namespace + '/' + workload.application
}
