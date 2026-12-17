import { useId, useState } from 'react'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import type { Report } from './types'

type Estimate = NonNullable<Report['reconnectPlan']>
type Domain = Report['domainLoss'][number]
const hint = 'text-xs leading-5 text-muted-foreground'

export function ReconnectBudget({ plan, domains }: { plan: Estimate; domains: Domain[] }) {
  const id = useId()
  const [percent, setPercent] = useState(100)
  const { backendPeak, backendBatch, backendWaves, poolPeak } = plan
  // Count partial clients conservatively. The slider only changes the number
  // that must drain, never the Manager's estimate for a full replacement.
  const oldClients = Math.ceil(poolPeak * percent / 100)
  const hasEstimates = domains.some(d => d.poolReconnect)
  const hasBatch = backendBatch > 0 && backendWaves > 0
  return <section aria-label="Reconnect budget">
    <Card>
      <CardHeader>
        <CardTitle>Reconnect budget</CardTitle>
        <p className="text-muted-foreground">Local capacity estimate only. This does not change your plan, close connections or retry application writes.</p>
      </CardHeader>
      <CardContent className="grid min-w-0 items-start gap-5 lg:grid-cols-[minmax(0,1fr)_minmax(0,2fr)]">
        <section aria-label="PostgreSQL backends" className="min-w-0 space-y-2">
          <h3 className="font-medium">PostgreSQL backends</h3>
          <p className={hint}>Assume every writer connection reconnects at peak rollout. Each wave uses the reconnect reserve and preserves operations slots and positive headroom.</p>
          <dl className="space-y-1.5 tabular-nums">
            <div className="flex justify-between gap-2"><dt>Peak backends</dt><dd>{backendPeak}</dd></div>
            <div className="flex justify-between gap-2"><dt>Backends per wave</dt><dd>{hasBatch ? backendBatch : '—'}</dd></div>
            <div className="flex justify-between gap-2"><dt>Full reconnect waves</dt><dd>{hasBatch ? backendWaves : '—'}</dd></div>
          </dl>
          {!hasBatch && <p className="text-destructive">No backend batch available. Check the reserves and PostgreSQL headroom.</p>}
        </section>
        <section aria-label="Supavisor clients" className="min-w-0 space-y-3">
          <h3 className="font-medium">Supavisor clients</h3>
          {poolPeak === 0 ? <p className={hint}>No pooled client demand in this plan.</p> : <>
            {!hasEstimates ? <p className={hint}>No per-domain reconnect estimates in this report.</p> : <>
              <div id={id + '-assumptions'} className={hint}>
                <p>“Drain first” applies only when all {poolPeak} new clients connect at once. It counts old connections to close beforehand.</p>
                <p>“Full reconnect waves” assumes each batch closes the old connections it replaces before the next batch starts.</p>
              </div>
              <div className="space-y-1">
                <div className="flex flex-wrap justify-between gap-1">
                  <label htmlFor={id} className="font-medium">Old clients still connected</label>
                  <span className="tabular-nums">{percent}% · {oldClients} of {poolPeak}</span>
                </div>
                <input id={id} className="block h-6 w-full min-w-0 cursor-pointer accent-primary focus-visible:outline-2 focus-visible:outline-ring"
                  type="range" min={0} max={100} step={1} value={percent}
                  aria-describedby={id + '-assumptions'}
                  aria-valuetext={percent + '% · ' + oldClients + ' of ' + poolPeak + ' clients'}
                  onChange={e => setPercent(e.target.valueAsNumber)} />
              </div>
              <div className="divide-y border-t" aria-live="polite">
                {domains.map(domain => <PoolLoss key={domain.domain} domain={domain} peak={poolPeak} oldClients={oldClients} />)}
              </div>
            </>}
          </>}
        </section>
      </CardContent>
    </Card>
  </section>
}

function PoolLoss({ domain, peak, oldClients }: { domain: Domain; peak: number; oldClients: number }) {
  const { poolReconnect: pool, survivingMembers, sql, writer } = domain
  const label = 'Supavisor without ' + domain.domain
  if (!pool) return <p className={hint + ' py-3'}>{label} · Estimate unavailable</p>
  const { overlapSlots, survivingCapacity, waves } = pool
  const missingRoute = survivingMembers < 2 || !sql || !writer
  const shortfall = Math.max(0, peak - survivingCapacity)
  const canOverlap = !missingRoute && !shortfall && waves > 0 && overlapSlots > 0
  const drain = Math.max(0, oldClients - (canOverlap ? overlapSlots : 0))
  return <section className="space-y-2 py-3 last:pb-0" aria-label={label}>
    <h4 className="font-medium">{domain.domain} offline</h4>
    <dl className="grid min-w-0 grid-cols-2 gap-3 tabular-nums sm:grid-cols-4">
      <div><dt className={hint}>Surviving slots</dt><dd>{survivingCapacity}</dd></div>
      <div><dt className={hint}>Old clients allowed</dt><dd>{overlapSlots}</dd></div>
      <div><dt className={hint}>Full reconnect waves</dt><dd>{canOverlap ? waves : '—'}</dd></div>
      <div><dt className={hint}>Drain first</dt><dd className={drain ? 'font-medium text-destructive' : 'font-medium'}>{drain}</dd></div>
    </dl>
    {missingRoute && <p className="text-destructive">Restore quorum and both SQL and writer access before reconnecting.</p>}
    {shortfall > 0 && <p className="text-destructive">Even after draining all old clients, peak demand exceeds capacity by {shortfall}.</p>}
    {!canOverlap && !shortfall && !missingRoute && <p className="text-destructive">No overlap available. Close old clients before opening replacements.</p>}
  </section>
}
