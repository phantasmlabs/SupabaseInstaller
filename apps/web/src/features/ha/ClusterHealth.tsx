import { ClusterAlerts, LiveResources, type LiveOperations } from './ClusterOperations'
import { useEffect, useState } from 'react'
import type { ProjectServersState } from './AddServer'

export type HealthSample = {
  operations?:LiveOperations
  alerts?:string[]
  heartbeat?:number
  at: number
  blocked?: 'identity' | 'quorum' | 'controller' | 'writer' | 'sync' | 'gateway' | 'external'
  quorum?: 'ready' | 'failed' | 'unknown'
  voters?: number
  controller?: 'recorded' | 'disabled' | 'vacant' | 'busy' | 'unknown'
  holder?: string
  term?: number
  writer?: string
  sync?: number
  expected?: number
  gateway?: 'absent' | 'starting' | 'ready' | 'degraded'
  externalAt?: number
  externalCertificateDays?: number
  external?: 'ready' | 'failed' | 'stale' | 'unknown'
}

const labels = {quorum:'etcd quorum', controller:'Controller holder', writer:'Database writer',
  sync:'Synchronous replicas', gateway:'HAProxy gateway', external:'External probe'} as const

function fresh(h: HealthSample, now: number) {
  return Number.isFinite(h.at) && h.at*1000 <= now+5000 && now-h.at*1000 <= 60000
}

// Observations can suppress a contradictory summary. They cannot enable failover.
export function healthBlocked(data?: ProjectServersState) {
  const h = data?.health
  const starter = data?.starter
  if (!h) return !!starter?.automatic
  const now=Date.now()
  return !fresh(h, now) || !!h.blocked || h.quorum !== 'ready' || h.writer !== starter?.primary ||
    h.sync !== h.expected || h.controller !== 'recorded' || !h.heartbeat || !fresh({...h,at:h.heartbeat},now) ||
    !h.holder || ![starter?.primary,starter?.standby].includes(h.holder) || !h.term ||
    !!starter?.automatic && (h.voters !== 3 || h.expected !== 1)
}

export function ClusterHealth({ data }: { data?: ProjectServersState }) {
  const [clock, setClock] = useState(Date.now)
  useEffect(() => {
    const timer = window.setInterval(() => setClock(Date.now()), 5000)
    return () => window.clearInterval(timer)
  }, [])
  const sample = data?.health
  const stale = sample && !fresh(sample, Math.max(clock, Date.now()))
  const h = !stale && !data?.busy ? sample : undefined
  const values = {
    quorum: h?.quorum === 'ready' ? 'Confirmed · '+h.voters+' registered' : h?.quorum === 'failed' ? 'Not confirmed' : undefined,
    controller: h?.holder ? h.holder+' · Term '+h.term+(h.controller === 'busy' ? ' · Busy' : ' · Recorded')
      : h?.controller === 'disabled' ? 'Disabled' : h?.controller === 'vacant' ? 'No holder' : undefined,
    writer: h?.writer,
    sync: h?.expected === 0 ? 'Not configured' : h?.sync != null ? h.sync+' / '+h.expected+' verified' : undefined,
    gateway: h?.gateway && {ready:'Ready', absent:'Not deployed', starting:'Starting', degraded:'Degraded'}[h.gateway],
    external: h?.externalAt && (Math.max(clock, Date.now()) - h.externalAt*1000 > 60000) ? 'Stale' : h?.external && {ready:'Passed', failed:'Failed', stale:'Stale', unknown:'Unknown'}[h.external]+(h.externalCertificateDays==null?'':' · TLS '+h.externalCertificateDays+' days'),
  }
  return <section className="my-3 rounded-lg border border-border text-xs" aria-label="Cluster health">
    <header className="flex flex-wrap items-center justify-between gap-2 border-b border-border px-4 py-3">
      <strong className="font-medium">Cluster health</strong>
      <span className="text-muted-foreground">{data?.busy ? 'Operation in progress' : stale ? 'Stale sample' :
        sample ? 'Sampled '+new Date(sample.at*1000).toLocaleTimeString() : 'No live sample'}</span>
    </header>
    {data?.readOnly && <p className="px-4 pt-3">Read-only access · Cluster changes disabled</p>}
    {h?.blocked && <p role="alert" className="px-4 pt-3 text-destructive">Verification stopped · {h.blocked === 'identity' ? 'Project identity' : labels[h.blocked]}</p>}
    <dl className="grid grid-cols-1 gap-x-6 gap-y-4 p-4 sm:grid-cols-2 lg:grid-cols-3">
      {(Object.keys(labels) as (keyof typeof labels)[]).map(key => {
        const value = values[key]
        const failed = h?.blocked === key || ['Failed','Degraded','Not confirmed'].includes(value ?? '')
        const good = ['Ready','Passed'].includes(value ?? '') || key === 'writer' && !!value ||
          key === 'sync' && !!h?.expected && h.sync === h.expected || key === 'quorum' && h?.quorum === 'ready'
        return <div key={key} className="min-w-0">
          <dt className="text-muted-foreground">{labels[key]}</dt>
          <dd className="mt-1 flex items-center gap-2 font-medium [overflow-wrap:anywhere]">
            <span aria-hidden="true" className={'size-2 shrink-0 rounded-full '+(failed ? 'bg-destructive' : good ? 'bg-primary' : 'bg-muted-foreground/50')}/>
            {h?.blocked === key ? 'Unverified' : value ?? 'Unknown'}
          </dd>
        </div>
      })}
    </dl>
    {h?.heartbeat && <p className="px-4 pb-3 text-muted-foreground">Controller renewal · {new Date(h.heartbeat*1000).toLocaleString()}</p>}
    <ClusterAlerts codes={stale?['sample']:h?.alerts}/>
    {h?.operations && <LiveResources value={h.operations}/>}
  </section>
}
