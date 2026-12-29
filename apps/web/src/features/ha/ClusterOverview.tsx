import { SnapshotTopology } from './NodeTopology'
import { Link } from 'react-router-dom'
import type { Snapshot } from './ElasticPanel'
import { Facts, MetricStrip } from './ClusterWorkspace'

const number = new Intl.NumberFormat('en', { maximumFractionDigits: 1 })

export function clusterIssues(s: Snapshot) {
  const messages: string[] = []
  for (const i of s.infrastructure ?? []) if (i.instances.length < i.desired) messages.push(i.role + " · " + i.instances.length + "/" + i.desired + " running")
  const offline = s.nodes.filter(n => !n.ready)
  if (offline.length) messages.push('Not ready: ' + offline.map(n => n.name).join(', '))
  if (s.pending) messages.push(s.pending + ' pending pods')
  for (const service of s.services) {
    if (service.ready < service.desired) messages.push(service.role + ' has ' + service.ready + ' of ' + service.desired + ' replicas ready')
  }
  if (s.database?.failures) messages.push(s.database.failures + ' failed database checks')
  if (s.connections && s.connections.required > s.connections.budget) messages.push('Rollout exceeds the connection budget')
  return messages
}

export function ServiceReadiness({ services }: Pick<Snapshot, 'services'>) {
  return <section className="cluster-block"><h2>Application services</h2>
    {services.length === 0 && <p>No service samples available.</p>}
    {services.map(v => <div className="replica-row" key={v.role}>
      <strong>{v.role === "manager" ? "Panel proxy" : v.role}</strong>
      <div className="replica-meter" data-short={v.ready < v.desired}>
        <span style={{ width: (v.desired ? Math.min(100, v.ready / v.desired * 100) : 0) + '%' }} />
      </div>
      <span>{v.ready} / {v.desired} ready</span>
      <span>{v.rps == null ? '—' : number.format(v.rps) + ' req/s'}</span>
    </div>)}
  </section>
}

export function DatabaseSummary({ database }: Pick<Snapshot, 'database'>) {
  if (!database) return <section className="cluster-block"><h2>Database</h2><p>No database report available.</p></section>
  return <Facts title="Database" rows={[
    ['Primary', database.primary || 'Unknown'],
    ['Standbys', database.replicas.join(', ') || 'None reported'],
    ['Recovery phase', database.phase],
  ]} />
}

export function ClusterOverview({ snapshot: s, historical = false }: { snapshot: Snapshot; historical?: boolean }) {
  const ready = s.nodes.filter(n => n.ready).length
  const traffic = s.services.length && s.services.every(v => v.rps != null)
    ? number.format(s.services.reduce((sum, v) => sum + (v.rps ?? 0), 0)) : '—'
  const replicas = s.services.reduce((sum, v) => sum + v.ready, 0)
  const desired = s.services.reduce((sum, v) => sum + v.desired, 0)
  const issues = clusterIssues(s)
  const docker = s.runtime === 'docker'
  const workers = s.nodes.filter(n => n.schedulable)
  return <>
    {!historical && !s.stale && !!issues.length && <div className="cluster-alert" role="alert">{issues.join(' · ')}
      <Link to="../infrastructure" relative="path">Inspect infrastructure →</Link>
    </div>}
    <MetricStrip items={[
      [docker ? 'Nodes ready' : 'Nodes ready', s.nodes.length ? ready + ' / ' + s.nodes.length : '—', docker ? 'Database and applications' : s.nodes.filter(n => n.ready && n.schedulable).length + ' available for scheduling'],
      ['Replicas ready', s.services.length ? replicas + ' / ' + desired : '—', s.services.length + ' services reporting'],
      docker ? ['Requests / sec', s.services.reduce((sum,v) => sum + (v.rps ?? 0),0), 'API and dashboard'] : ['Requests / sec', traffic, 'Across reported services'],
      docker ? ['Docker workers', workers.filter(n => n.ready).length, 'Autoscaling · 2–3'] : ['Connections', s.connections ? s.connections.required + ' / ' + s.connections.budget : '—', 'Required for rollout'],
    ]} />
    <SnapshotTopology snapshot={s} historical={historical} />
    <div className="cluster-split"><ServiceReadiness services={s.services} /><DatabaseSummary database={s.database} /></div>
  </>
}
