import { memberLabel } from './StarterRoles'
import { DockerTopology } from "./DockerTopology"
import { useState } from 'react'
import { Database, Network, Server, X } from 'lucide-react'
import type { Snapshot } from './ElasticPanel'
import './NodeTopology.css'

const labels: Record<string, string> = { manager: 'Manager front end', postgres: 'PostgreSQL', pgbouncer: 'PgBouncer', 'db-metrics': 'DB metrics', rest: 'REST API', functions: 'Edge Functions', auth: 'Auth', storage: 'Storage', realtime: 'Realtime', gateway: 'Gateway', writer: 'Writer proxy', supavisor: 'Supavisor' }
type Node = { workloads?: Snapshot['nodes'][number]['workloads']; name: string; ready?: boolean; detail: string; extra: string }
type Props = { name: string; nodes: Node[]; database?: Pick<NonNullable<Snapshot['database']>, 'primary' | 'replicas'> & Partial<Snapshot['database']>; heartbeat?: boolean; historical?: boolean }

export function SnapshotTopology({ snapshot, historical }: { snapshot: Snapshot; historical?: boolean }) {
  if (snapshot.runtime === "k3s" || snapshot.controller) return <DockerTopology snapshot={snapshot} historical={historical} />
  return <NodeTopology name={snapshot.application} database={snapshot.database} historical={historical || snapshot.stale}
    nodes={snapshot.nodes.map(n => ({ ...n, detail: snapshot.runtime === 'docker' ? 'Docker' : memberLabel(n),
      extra: snapshot.runtime === 'docker' ? n.schedulable ? 'Elastic worker' : 'Database node' : n.schedulable ? 'Scheduling enabled' : 'Scheduling paused' }))} />
}

export function NodeTopology({ name, nodes, database, heartbeat, historical }: Props) {
  const [selected, select] = useState<string>()
  const current = nodes.find(n => n.name === selected)
  const label = (node: Node) => node.ready == null ? 'Unknown' : heartbeat
    ? node.ready ? 'Online' : 'Offline' : node.ready ? 'Ready' : 'Not ready'
  const role = (node: Node) => database?.primary === node.name ? 'Primary'
    : database?.replicas.includes(node.name) ? 'Standby' : undefined
  const primary = nodes.find(n => role(n) === 'Primary')
  const standbys = nodes.filter(n => role(n) === 'Standby')
  const linked = primary && standbys.length > 0
  const other = linked ? nodes.filter(n => !role(n)) : []
  const card = (node: Node) => (
    <button className="topology-card" type="button" aria-pressed={current === node} onClick={() => select(current === node ? undefined : node.name)}>
      <span className="topology-title"><Server size={16} /><strong>{node.name}</strong>
        <span className="node-state" data-ready={node.ready}>{label(node)}</span>
      </span>
      <span className="topology-meta">{node.detail}
        {role(node) && <span><Database size={12} />{role(node)}</span>}
      </span>
      <span className="topology-services">
        {node.workloads?.length ? node.workloads.map(w => <span key={w.role} data-short={node.ready === false || !w.running || w.ready < w.running}>
          {labels[w.role] ?? w.role}{w.running > 1 && ' × ' + w.running}
          {node.ready === false ? ' · Unknown' : !w.running ? ' · Not running' : w.ready < w.running && ' · ' + w.ready + '/' + w.running + ' ready'}
        </span>) : node.workloads ? 'No running services reported' : 'Services not reported'}
      </span>
    </button>
  )
  return <section className="cluster-block topology" aria-label="Node topology">
    <div className="topology-heading"><h2>Node topology</h2>
      <span>{historical ? 'Historical · ' : ''}{heartbeat ? 'Deployment records · ' : ''}{nodes.length} {nodes.length === 1 ? 'node' : 'nodes'}</span>
    </div>
    {database?.primary && database.replicas.length > 0 && (!linked || standbys.length !== database.replicas.length) &&
      <p className="topology-external">PostgreSQL replication · {database.primary} → {database.replicas.join(', ')}</p>}
    {!nodes.length ? <p>No nodes reported.</p> : <>
      <div className="topology-map" data-replication={!!linked}><div className="topology-tree">
        {linked ? <div className="topology-source">{card(primary)}
          <span className="topology-flow">PostgreSQL replication</span>
        </div> : <div className="topology-root"><Network size={17} />{name}</div>}
        <div className="topology-branches">
          {(linked ? standbys : nodes).map(node => <div key={node.name} className="topology-branch">
            {linked && <span className="topology-arrow" aria-label={primary.name + ' replicates to ' + node.name} role="img" />}
            {card(node)}
          </div>)}
        </div>
      </div></div>
      {!!other.length && <div className="topology-others">{other.map(node => <div key={node.name}>{card(node)}</div>)}</div>}
      {current && <div className="topology-inspector" role="status">
        <strong>{current.name}</strong><span>{current.extra}</span>
        {role(current) && <span>PostgreSQL · {role(current)}</span>}
        <button type="button" aria-label="Close node details" onClick={() => select(undefined)}><X size={16} /></button>
      </div>}
    </>}
  </section>
}
