import { useState } from 'react'
import { apiFetch } from '@/api/client'
import { Button } from '@/components/ui/button'
import type { HAGateway } from './types'

type Props = { primaryId: string; gateways: HAGateway[]; disabled: boolean }
type Report = { primaryId: string; checkedAt: string; routes: { id: string; seat: string; verified: boolean }[] }

export function GatewayRoutes(props: Props) {
  const key = props.primaryId + props.gateways.map(g => g.id + g.state).sort().join()
  return <RouteCheck key={key} {...props} />
}

function RouteCheck({ primaryId, gateways, disabled }: Props) {
  const [result, setResult] = useState<Report | 'pending' | 'error'>()
  async function check() {
    setResult('pending')
    try {
      const report = await apiFetch<Report>('/api/ha/primaries/' + primaryId + '/gateway-routes', { method: 'POST' })
      if (report.primaryId !== primaryId || !Number.isFinite(Date.parse(report.checkedAt)) ||
        !Array.isArray(report.routes) || report.routes.length !== gateways.length ||
        !gateways.every(g => report.routes.some(r => r.id === g.id && r.seat === g.seat && typeof r.verified === 'boolean'))) {
        throw new Error('Changed gateways')
      }
      setResult(report)
    } catch { setResult('error') }
  }
  return <div className="space-y-1">
    <Button variant="outline" size="sm" disabled={disabled || result === 'pending'} onClick={() => void check()}>
      {result === 'pending' ? 'Checking gateways…' : 'Check all gateways'}
    </Button>
    {result === 'error' && <p role="alert">Could not confirm gateway placement. Refresh apps and retry.</p>}
    {typeof result === 'object' && <div role="status" className="text-sm">
      <p>Verified {result.routes.filter(r => r.verified).length} of {result.routes.length} gateways at {new Date(result.checkedAt).toLocaleTimeString()}</p>
      {result.routes.map(r => <p key={r.id} className={r.verified ? '' : 'text-destructive'}>
        {r.seat} · {r.verified ? 'Verified' : 'Unconfirmed'}
      </p>)}
    </div>}
  </div>
}
