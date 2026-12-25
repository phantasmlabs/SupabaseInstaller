import { healthBlocked } from '../ha/ClusterHealth'
import { APIError } from '@/api/client'
import type { Project } from '@/api/types'
import type { ProjectServersState } from '../ha/AddServer'
import type { Snapshot } from '../ha/ElasticPanel'

type Input = {
  mode: 'S' | 'H' | 'K'
  project?: Project
  snapshot?: Snapshot
  live?: ProjectServersState
  sampled?: number
  error?: unknown
  disabled?: boolean
  stale?: boolean
}

const groups = {S:'Standalone',H:'Native HA',K1:'V3 single',K2:'Two voters',K3:'Two data nodes and witness',
  K3D:'Three data nodes',unknown:'Unconfirmed'} as const

// Presentation only. Never use this projection to authorize a change.
export function capabilities({mode,project,snapshot,live,sampled,error,disabled,stale}:Input) {
  const starter = live?.starter
  const db = snapshot?.database
  const nodes = live?.nodes ?? snapshot?.nodes ?? []
  const ready = (name?:string) => !!name && nodes.filter(n=>n.name===name && n.ready).length===1
  const witness = starter?.witness
  const pair = starter?.primary && starter.standby && starter.primary !== starter.standby
  const three = db?.primary && db.replicas?.length===2 && new Set([db.primary,...db.replicas]).size===3
  const topology: keyof typeof groups = mode !== 'K' ? mode : snapshot?.runtime==='docker' ? 'unknown'
    : three && !starter ? 'K3D' : three ? 'unknown'
    : pair && witness && ![starter.primary,starter.standby].includes(witness) ? 'K3'
    : pair && !witness && !nodes.some(n=>n.role==='witness') ? 'K2'
    : !witness && !starter?.standby && !nodes.some(n=>['witness','mixed','standby'].includes(n.role??'')) &&
      (starter?.phase==='single' || (!starter && db?.phase==='single' && !db.replicas?.length)) ? 'K1' : 'unknown'
  const state = error instanceof APIError && [401,403].includes(error.status) ? 'Permission denied'
    : error instanceof APIError && error.status===404 ? 'Not installed'
    : error ? 'Unreachable' : stale || snapshot?.stale ? 'Stale'
    : disabled ? 'Disabled' : topology==='unknown' ? 'Missing topology evidence' : undefined
  const automatic = !healthBlocked(live) && !state && topology==='K3' && starter?.phase==='protected' && starter.automatic===true &&
    starter.synchronous===true && !live?.busy && ready(starter.primary) && ready(starter.standby) &&
    ready(witness) && nodes.filter(n=>n.role==='witness').length===1 && nodes.some(n=>n.role==='witness' && n.name===witness)
  const reason = state ?? (topology==='S'||topology==='K1' ? 'No standby'
    : topology==='K2' ? 'No independent witness' : topology==='K3' ? automatic ? 'Controller reports protection'
    : 'Witness, controller or replication unconfirmed' : 'Controller evidence unavailable')
  const entry = starter?.entry
  const ingress = entry?.phase==='available' ? 'Managed entry available'
    : entry?.managed===true ? 'Managed · '+entry.phase : entry?.managed===false ? 'External' : 'Unknown'
  const replicas: {name:string; desired?:number; ready?:number}[] =
    snapshot?.services?.map(s=>({name:s.role,desired:s.desired,ready:s.ready})) ??
    Object.entries(project?.services ?? {}).map(([name,on])=>({name,desired:mode==='S' && typeof on==='boolean' ? Number(on) : undefined}))
  for (const service of snapshot?.infrastructure ?? []) {
    if (!replicas.some(r=>r.name===service.role)) {
      replicas.push({name:service.role,desired:service.desired,ready:service.instances?.length})
    }
  }
  if (!replicas.length && live?.nodes.length && live.nodes.every(n=>Array.isArray(n.workloads))) {
    const counts = new Map<string,number>()
    for (const node of live.nodes) for (const w of node.workloads ?? []) {
      counts.set(w.role,(counts.get(w.role) ?? 0)+w.ready)
    }
    for (const [name,ready] of counts) replicas.push({name,ready})
  }
  return {topology,reason,automatic,ingress,replicas,at:snapshot?.at ? snapshot.at*1000 : sampled}
}

export function Capabilities(input:Input) {
  const data = capabilities(input)
  return <details className="my-2 text-xs text-muted-foreground">
    <summary className="cursor-pointer">Capabilities · {groups[data.topology]}</summary>
    <div className="mt-2 space-y-1 whitespace-normal">
      <p>Entry · {data.ingress}</p>
      <p>Automatic failover · {data.automatic ? 'Reported active' : 'Not confirmed'} · {data.reason}</p>
      <p>Sample · {data.at ? new Date(data.at).toLocaleString() : 'Unknown'}</p>
      {data.replicas.length ? <table className="text-left"><thead><tr><th>Service</th><th className="px-3">Desired</th><th>Ready</th></tr></thead>
        <tbody>{data.replicas.map(r=><tr key={r.name}><td>{r.name}</td><td className="px-3">{r.desired ?? '—'}</td><td>{r.ready ?? '—'}</td></tr>)}</tbody>
      </table> : <p>Replica counts unavailable</p>}
    </div>
  </details>
}
