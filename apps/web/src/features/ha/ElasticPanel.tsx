import type { Member } from './StarterRoles'
import { useQuery } from '@tanstack/react-query'
import { apiFetch } from '@/api/client'
import { sessionQueryOptions } from '@/api/session'
import { Button } from '@/components/ui/button'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'

export interface Snapshot {
  runtime?: 'docker' | 'k3s'
  infrastructure?: {role: string; instances: string[]; desired: number}[]
  metrics?: {name: string; service: string; cpu: number; memory: number}[]
  controller?: string
  application: string; namespace: string; cluster: string; at: number; stale: boolean
  signal: 'up' | 'down' | 'hold'; reason: string; pending: number
  nodes: {name: string; role?: Member['role']; control: boolean; ready: boolean; schedulable: boolean; workloads?: {role: string; running: number; ready: number}[]}[]
  services: {role: string; desired: number; ready: number; managed: boolean; rps: number | null}[]
  connections?: {pool: number; required: number; budget: number}
  compute?: {min: number; max: number; pending: string; reserved: number; monthly: number | null; month: string}
  database?: {links?: {name: string; mode: string; lag: number | null}[]; pool: string; primary: string; replicas: string[]; phase: string; failures: number}
  events: {at: number; source: string; action: string; node: string}[]
}

const when = (seconds: number) => new Date(seconds * 1000).toLocaleString()
const signal = {up: 'More capacity requested', down: 'Capacity can decrease', hold: 'Hold capacity'}

export function useElasticSnapshot(enabled: boolean) {
  return useQuery({
    queryKey: ['ha-preflight', 'elastic'],
    queryFn: ({ signal }) => apiFetch<Snapshot>('/api/ha/elastic', { signal }),
    enabled, refetchInterval: query => query.state.data?.runtime === 'docker' ? 4000 : 30000, retry: false, gcTime: 0,
  })
}

export function ElasticPanel() {
  const enabled = useQuery({ ...sessionQueryOptions(), enabled: false }).data?.elastic === true
  const query = useElasticSnapshot(enabled)
  if (!enabled) return null
  const s = query.data
  return <Card>
    <CardHeader className="flex flex-row items-center justify-between gap-3">
      <CardTitle>Capacity</CardTitle>
      <Button variant="outline" disabled={query.isFetching} onClick={() => void query.refetch()}>Refresh capacity</Button>
    </CardHeader>
    <CardContent className="space-y-4 text-sm">
      {query.isError ? <p role="alert">Snapshot unavailable. Check the dashboard exporter and read-only mount.</p>
        : !s ? <p>Loading capacity…</p> : <>
          <p><strong>{s.namespace} / {s.application}</strong> · Cluster {s.cluster} · Sampled {when(s.at)}</p>
          {s.stale ? <p role="alert">Historical snapshot. Check the exporter before changing capacity.</p> :
            <p><strong>{signal[s.signal]}</strong> · {s.reason}{s.runtime !== 'docker' && <> · {s.pending} pending pods</>}</p>}
          {s.runtime !== 'docker' && <div className="grid gap-3 sm:grid-cols-2">
            <div><strong>Nodes · {s.nodes.filter(n => n.schedulable).length} schedulable of {s.nodes.length}</strong>
              {s.nodes.map(n => <p key={n.name}>{n.name} · {n.control ? 'Control plane' : 'Worker'} · {!n.ready ? 'Not ready' : n.schedulable ? 'Ready' : 'Unavailable for scheduling'}</p>)}
            </div>
            <div><strong>Budgets</strong>
              <p>{s.connections ? `REST needs ${s.connections.required} of ${s.connections.budget} connections during rollout · Pool ${s.connections.pool}` : 'Connection budget unavailable'}</p>
              {s.compute && <><p>Compute range {s.compute.min}–{s.compute.max} nodes · {s.compute.pending || 'No pending action'}</p>
                {s.compute.monthly != null && <p>{s.compute.month} · Reserved {s.compute.reserved} of {s.compute.monthly} cents</p>}</>}
            </div>
          </div>}
          {s.services.length ? <Table>
            <TableHeader><TableRow>{['Service','Ready / desired','Requests/s',s.runtime === 'docker' ? 'Autoscaling' : 'Managed HPA'].map(h => <TableHead key={h}>{h}</TableHead>)}</TableRow></TableHeader>
            <TableBody>{s.services.map(v => <TableRow key={v.role}><TableCell>{v.role}</TableCell><TableCell>{v.ready} / {v.desired}</TableCell><TableCell>{v.rps ?? 'Unavailable'}</TableCell><TableCell>{v.managed ? 'Yes' : 'No'}</TableCell></TableRow>)}</TableBody>
          </Table> : <p>Service metrics unavailable</p>}
          {s.database && <div><strong>Database journal · {s.database.pool}</strong>
            <p>Recorded primary {s.database.primary} · Standbys {s.database.replicas.join(', ') || 'None recorded'}</p>
            <p>Recovery phase {s.database.phase} · Failed checks {s.database.failures}</p>
          </div>}
          <details><summary className="cursor-pointer">Controller history ({s.events.length})</summary>
            {s.events.length ? <ol className="max-h-64 overflow-auto">{s.events.map((e,i) => <li key={i}>{when(e.at)} · {e.source} · {e.action} · {e.node}</li>)}</ol> : <p>No controller events recorded.</p>}
          </details>
        </>}
    </CardContent>
  </Card>
}
