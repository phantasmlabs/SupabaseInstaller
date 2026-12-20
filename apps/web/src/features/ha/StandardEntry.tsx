import { useState } from 'react'
import { LoaderCircle, Network } from 'lucide-react'
import { APIError, apiFetch } from '@/api/client'
import { Button } from '@/components/ui/button'
import { projectServersEndpoint, type ProjectServersState } from './AddServer'

function witnessUID({starter, nodes}: ProjectServersState) {
  if (starter?.phase !== 'protected' || !starter.automatic || !starter.synchronous) return
  const names = [starter.primary, starter.standby, starter.witness]
  if (new Set(names).size !== 3 || names.some(name => !name)) return
  const voters = nodes.filter(n => names.includes(n.name))
  if (voters.length !== 3 || new Set(voters.map(n => n.name)).size !== 3 ||
      voters.some(n => !n.ready || !n.control)) return
  return voters.find(n => n.name === starter.witness && n.role === 'witness')?.uid
}

export function StandardEntry({projectId, data, refresh}: {
  projectId: string; data: ProjectServersState; refresh: () => void | Promise<unknown>
}) {
  const [pending, setPending] = useState(false)
  const [error, setError] = useState('')
  const entry = data.starter?.entry
  if (!entry) return null
  const uid = witnessUID(data)
  const ready = entry.phase === 'ready'
  const working = pending || entry.phase === 'deploying'
  const deployable = uid && (entry.phase === 'available' || entry.phase === 'degraded' || (ready && entry.managed))
  const blocked = working || data.busy || !!data.plan || !!data.resumeUID
  async function deploy() {
    if (blocked || !deployable) return
    setPending(true)
    setError('')
    try {
      const result = await apiFetch<ProjectServersState>(projectServersEndpoint(projectId), {
        method: 'POST', body: JSON.stringify({action:'entryDeploy', uid}),
      })
      if (result.cluster !== data.cluster || !['ready','deploying'].includes(result.starter?.entry?.phase ?? '')) throw new Error()
    } catch (e) {
      setError(e instanceof APIError ? e.message : 'Deployment not confirmed. Refresh the cluster before retrying.')
    } finally {
      try { await refresh() } finally { setPending(false) }
    }
  }
  return <section aria-label="Standard Elastic HA" className="flex flex-wrap items-center gap-3 rounded-lg border p-4">
    <span className="cc-icon"><Network aria-hidden="true" /></span>
    <div className="min-w-0 flex-1 basis-60 space-y-1 text-xs text-muted-foreground" aria-live="polite">
      <h2 className="text-sm font-medium text-foreground">Standard Elastic HA</h2>
      <p className="break-words">{working ? 'Checking HTTPS gateways and HAProxy…' :
        ready ? <>Private ingress ready{entry.address && <> · <code>{entry.address}</code></>}</> :
        entry.message || (deployable ? 'Deploy HAProxy and authenticated HTTPS gateways on both data nodes.' :
        'Verify all three voters, synchronous replication and automatic failover before deployment.')}</p>
      {entry.managed && ready && <p>Dual HTTPS gateways · API key verification enabled</p>}
      {entry.managed && entry.cacheTable && <p>Redis policy · anonymous reads from <code>public.{entry.cacheTable}</code> only</p>}
      {entry.vip && <p>{entry.vipMode === 'aliyun-havip' ? 'Alibaba Cloud HaVip' : 'Floating IP'} <code>{entry.vip}</code> · {entry.holder ? <>Announced by <code>{entry.holder}</code></> : 'Awaiting announcer'}</p>}
      {ready && <p>Public failover unverified</p>}
      {error && <p role="alert" className="text-destructive">{error}</p>}
    </div>
    {deployable && <Button size="sm" variant="outline" disabled={blocked} onClick={deploy}>
      {working && <LoaderCircle className="animate-spin"/>}
      {ready ? 'Sync gateways' : entry.phase === 'degraded' ? 'Redeploy HAProxy' : 'Deploy HAProxy'}
    </Button>}
  </section>
}
