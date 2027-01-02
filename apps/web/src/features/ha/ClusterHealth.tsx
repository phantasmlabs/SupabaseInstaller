import { Globe2, Network, ServerCog, ShieldCheck, Database } from 'lucide-react'
import type { Services } from '@/api/types'
import { OverviewFact, OverviewServices, OverviewSummary } from '../project/OverviewSummary'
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

// Desired counts describe enabled components only. Pod readiness, routed
// endpoints and the verified writer remain separate observations.
function selectedServices(application: string, sample?: HealthSample) {
  const selected: Partial<Services> = {}
  if (!sample || sample.blocked) return selected
  if (sample.writer) selected.database = true
  for (const role of ['auth', 'rest', 'functions', 'storage', 'realtime', 'studio'] as const) {
    const deployment = sample.operations?.workloads.find(d => d.name === application + '-' + role)
    if (deployment) selected[role] = deployment.desired > 0
  }
  return selected
}

export function ClusterHealth({ data, application }: { data?: ProjectServersState; application?: string }) {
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
  const reading = (key: keyof typeof labels) =>
    h?.blocked === key ? 'Unverified' : values[key] ?? 'Unknown'
  return <><section className="space-y-3 text-xs" aria-label="Cluster health">
    {data?.readOnly && <p className="px-4 pt-3">Read-only access · Cluster changes disabled</p>}
    {h?.blocked && <p role="alert" className="px-4 pt-3 text-destructive">Verification stopped · {h.blocked === 'identity' ? 'Project identity' : labels[h.blocked]}</p>}
    <ClusterAlerts codes={stale?['sample']:h?.alerts}/>
    <OverviewSummary database={reading('writer')} detail={data?.busy ? 'Operation in progress' : stale ? 'Stale sample' :
        sample ? 'Sampled '+new Date(sample.at*1000).toLocaleTimeString() : 'No live sample'}>
      <OverviewFact icon={<ShieldCheck />} label={labels.quorum} value={reading('quorum')} critical={h?.quorum === 'failed'} detail="Voting members" />
      <OverviewFact icon={<ServerCog />} label={labels.controller} value={reading('controller')}
        detail={h?.heartbeat ? 'Renewal · '+new Date(h.heartbeat*1000).toLocaleTimeString() : 'Failover controller'} />
      <OverviewFact icon={<Database />} label={labels.sync} value={reading('sync')} critical={h?.sync !== h?.expected} detail="Database replication" />
      <OverviewFact icon={<Network />} label={labels.gateway} value={reading('gateway')} critical={h?.gateway === 'degraded'} detail="Cluster ingress" />
      <OverviewFact icon={<Globe2 />} label={labels.external} value={reading('external')} critical={h?.external === 'failed'}
        detail={h?.externalAt ? new Date(h.externalAt*1000).toLocaleString() : 'External reachability'} />
    </OverviewSummary>
    {h?.operations && <LiveResources value={h.operations}/>}
  </section>
    {application && <OverviewServices selected services={selectedServices(application, h)} />}
  </>
}
