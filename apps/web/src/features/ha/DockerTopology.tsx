import { memberLabel } from './StarterRoles'
import { useState } from 'react'
import { ArrowDown, Database, Server, X } from 'lucide-react'
import type { Snapshot } from './ElasticPanel'
import { Button } from '@/components/ui/button'

const names: Record<string,string> = {
  objectPool:'Object storage', router:'Router', sql:'Pool ingress', managerBackend:'Manager', dcs:'DCS', studio:'Studio',
  meta:'Postgres Meta', controller:'Controller', backup:'Backups', provisioner:'Provisioner',
  studioEntry:'Studio ingress', oauth:'OAuth', manager:'Panel proxy', postgres:'PostgreSQL',
  rest:'REST API', functions:'Edge Functions', auth:'Auth', storage:'Storage', realtime:'Realtime',
  pgbouncer:'PgBouncer', 'db-metrics':'DB metrics', gateway:'Gateway', supavisor:'Supavisor', database:'PostgreSQL'
}
const title = (role: string) => names[role] ?? role
const bytes = (n?: number | null) => n == null ? 'Lag unknown' : n < 1024 ? n + ' B' : (n / 1024).toFixed(1) + ' KiB'
const modes: Record<string,string> = {sync:'Sync',async:'Async',quorum:'Quorum',potential:'Potential sync'}
type Selection = {node?: string; role?: string}
export function DockerTopology({snapshot: s, historical}: {snapshot: Snapshot; historical?: boolean}) {
  const [view, setView] = useState('Topology')
  const [selected, select] = useState<Selection>()
  const [focus, highlight] = useState('')
  const db = s.database
  const docker = s.runtime === 'docker'
  const workers = s.nodes.filter(n => n.role !== 'witness' && n.role !== 'standby' &&
    (n.schedulable || (!docker && n.workloads?.some(w => s.services.some(v => v.role === w.role)))))
  const members = s.nodes.filter(n => docker ? !n.schedulable : n.name === db?.primary || db?.replicas.includes(n.name))
  const witnesses = s.nodes.filter(n => n.role === 'witness')
  const pending = s.nodes.filter(n => n.role !== 'witness' && !members.includes(n) && !workers.includes(n))
  const limit = docker ? 3 : s.compute?.max
  const infra = s.infrastructure ?? []
  const stats = (name: string) => {
    const metrics = s.metrics?.filter(m => m.name === name) ?? []
    return metrics.length ? metrics.reduce((a,m) => a + m.cpu,0).toFixed(1) + '% CPU · ' +
      Math.round(metrics.reduce((a,m) => a + m.memory,0)) + ' MiB' : 'Metrics unavailable'
  }
  const role = selected?.role ?? ''
  const node = s.nodes.find(n => n.name === selected?.node)
  const shared = infra.find(i => i.role === role)
  const svc = s.services.find(i => i.role === role)
  const link = db?.links?.find(l => l.name === node?.name)
  const locations = s.nodes.filter(n => n.workloads?.some(w => w.role === role || role === 'database' && w.role === 'postgres'))
  const infraRoles = (roles: string[]) => infra.filter(i => roles.includes(i.role)).map(i =>
    <button className="dt-pill" key={i.role} data-bad={i.instances.length < i.desired} onClick={() => select({role:i.role})}>
      {title(i.role)} <span>{i.instances.length}/{i.desired}</span>
    </button>)
  const service = (v: Snapshot['services'][number]) =>
    <button className="dt-pill" key={v.role} data-bad={v.ready < v.desired} onClick={() => select({role:v.role})}>
      {title(v.role)} <span>{v.ready}/{v.desired}</span>
    </button>
  const card = (n: Snapshot['nodes'][number], database = false) => {
    const tags = n.workloads?.filter(w => !database || (!docker && ['postgres','pgbouncer','db-metrics'].includes(w.role)))
    const primary = n.name === db?.primary
    const replica = db?.replicas.includes(n.name) && (docker || database)
    const edge = db?.links?.find(l => l.name === n.name)
    return <div key={n.name} className="dt-node" data-dim={!!focus && focus !== n.name && !primary && focus !== db?.primary}
      data-selected={locations.includes(n) || node === n} onMouseEnter={() => highlight(n.name)} onMouseLeave={() => highlight('')}>
      {replica && view === 'Topology' && <button className="dt-edge" data-async={edge?.mode === 'async'} aria-label={db?.primary + ' replicates to ' + n.name} onClick={() => select({node:n.name})}>
        <ArrowDown size={13}/>{edge ? (modes[edge.mode] ?? edge.mode) + ' · ' + bytes(edge.lag) : 'Streaming'}
      </button>}
      <button className="dt-name" onClick={() => select({node:n.name})}>
        {!database && !members.includes(n) || n.schedulable && !database ? <Server size={15}/> : <Database size={15}/>} {n.name}
        <small data-bad={!n.ready}>{!n.ready ? 'Not ready' : primary ? 'Primary' : replica ? 'Standby' : n.role ? memberLabel(n) : n.schedulable ? 'Ready' : 'Checking'}</small>
      </button>
      {!!tags?.length && (n.schedulable || !docker) && <div className="dt-tags">{tags.map(w =>
        <button key={w.role} data-bad={!n.ready || !w.running || w.ready < w.running} onClick={() => select({role:w.role})}>
          {title(w.role)}{!n.ready ? ' · Unknown' : !w.running ? ' · Not running' : w.ready < w.running ? ` · ${w.ready}/${w.running} ready` : ''}
        </button>)}</div>}
      {view === 'Nodes' && <p>{stats(n.name)}</p>}
    </div>
  }
  return <section aria-label="Node topology" className="cluster-block dt">
    <div className="topology-heading"><h2>Node topology</h2>
      <div className="flex gap-1">{['Topology','Nodes','Services'].map(v => <Button key={v} size="sm" variant={v === view ? 'secondary' : 'ghost'} aria-pressed={view===v} onClick={() => { setView(v); select(undefined) }}>{v}</Button>)}</div>
    </div>
    <p>{historical || s.stale ? 'Historical · ' : ''}{docker ? 'Docker · One host' : 'K3s'} · {workers.length} workers · {members.length} database nodes</p>
    {view === 'Topology' ? <div className="dt-map">
      <h3>Traffic</h3><div className="dt-row">{infraRoles(['router','sql','studioEntry','oauth'])}</div>
      <div className="dt-direction"><ArrowDown size={14}/> API &amp; dashboard</div><h3>Application · {workers.length}{limit != null && ' / ' + limit} workers</h3>
      <div className="dt-row">{workers.map(n => card(n))}{docker && workers.length < 3 && <div className="dt-spare">+ Auto · Worker 3</div>}</div>
      {!!pending.length && <><h3>Scheduling paused</h3><div className="dt-row">{pending.map(n => card(n))}</div></>}
      <h3>Shared services</h3><div className="dt-row">{s.services.filter(v => ['realtime','supavisor'].includes(v.role)).map(service)}{infraRoles(['objectPool','managerBackend'])}</div>
      <div className="dt-direction"><ArrowDown size={14}/> Writer proxy</div><h3>Database · {db?.phase}</h3>
      <div className="dt-row">{members.filter(n => n.name === db?.primary).map(n => card(n, true))}{!members.some(n => n.name===db?.primary) && 'Waiting for primary'}</div>
      <div className="dt-row dt-branches">{members.filter(n => n.name !== db?.primary).map(n => card(n, true))}</div>
      {!!witnesses.length && <><h3>Witness</h3><div className="dt-row">{witnesses.map(n => card(n))}</div></>}
      <h3>Management</h3><div className="dt-row">{infraRoles(['controller','dcs','backup','studio','meta','provisioner'])}</div>
      {!infra.length && <p>Host telemetry unavailable</p>}
    </div> : view === 'Nodes' ? <div className="dt-row">{s.nodes.map(n => card(n))}</div> : <>
      <h3>Ready replicas</h3><div className="dt-row">{s.services.map(service)}</div>
      <h3>Running containers</h3><div className="dt-row">{infraRoles(infra.map(i => i.role))}</div>
    </>}
    {selected && <aside className="dt-details" aria-label="Topology details">
      <button className="float-right" aria-label="Close node details" onClick={() => select(undefined)}><X size={16}/></button>
      <strong>{node?.name ?? title(role)}</strong>
      {node && <><p>{stats(node.name)}</p><p>{node.workloads?.map(w => title(w.role)).join(' · ')}</p>
        {link && <p>{db?.primary} → {link.name} · {link.mode} · WAL lag {bytes(link.lag)}</p>}
        {node.schedulable && <p>{s.reason}</p>}
        {s.metrics?.filter(m => m.name === node.name).map(m => <p key={m.service}>{m.service} · {m.cpu}% · {m.memory} MiB</p>)}</>}
      {svc && <p>{svc.ready} / {svc.desired} ready · {svc.managed ? 'Autoscaling' : 'Fixed capacity'}</p>}
      {locations.length > 0 && <p>{locations.map(n => n.name).join(' · ')}</p>}
      {shared && <p>Running · {shared.instances.join(' · ') || 'None'}</p>}
      {docker && role === 'objectPool' && <p>Four independent Docker volumes · One host</p>}
      {docker && role === 'router' && <p>API · 18089 / 18091 · Dashboard · 18088 / 18090</p>}
      {docker && role === 'sql' && <p>Session · 18432 / 18434 · Transaction · 18543 / 18544</p>}
      {role === 'controller' && <p>Active · {s.controller}</p>}
      {docker && ['backup','managerBackend','controller'].includes(role) && <p>Active / standby · Shared local volume</p>}
      {role === 'storage' && <p>Object durability depends on the configured storage backend.</p>}
      {s.events.filter(e => e.node === node?.name).slice(0,3).map((e,i) => <p key={i}>{new Date(e.at*1000).toLocaleTimeString()} · {e.action}</p>)}
    </aside>}
  </section>
}
