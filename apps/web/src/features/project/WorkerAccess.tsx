import { useQuery, useQueryClient } from '@tanstack/react-query'
import { RefreshCw, ShieldCheck } from 'lucide-react'
import { apiFetch } from '@/api/client'
import { Alert } from '@/components/ui/alert'
import { Badge } from '@/components/ui/badge'
import { Card, CardAction, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Button } from '@/components/ui/button'
import { WorkerSession } from './WorkerSession'
import { WorkerEdge } from './WorkerEdge'
import { WorkerChange, fieldLabels, serviceLabels, type WorkerField, type ServiceField } from './WorkerChange'

export type WorkerAccess = {
  state: 'not-installed' | 'install' | 'names' | 'versions' | 'grant' | 'revoke'
  revision: number
  list: boolean
  versions: boolean
  runtime: 'ready' | 'unknown'
  runtimeWrite: boolean
  writableFields: WorkerField[]
  functionWrite: boolean
  deploy: boolean
  rollback: boolean
  undoFirstDeploy: boolean
  settingsRollback: boolean
  allowed?: string[]
  change?: {
    services?: Partial<Record<ServiceField, string>>
    servicePrevious?: ServiceField[]
    variables?: string[]
    variableHistory?: string[]
    deleted?: string[]
    managed?: boolean
    head: string
    revision: number
    values: Record<WorkerField, number>
    previous: WorkerField[]
    undoFirst?: string
    budget?: { parallelism: number; idleMs: number; totalMs: number }
  }
  delete: boolean
  variables: boolean
  secrets: false
  logs: boolean
}

const status = {
  'not-installed': 'Not installed',
  install: 'Awaiting authorization',
  names: 'Names only',
  versions: 'Names and versions',
  grant: 'Scoped access',
  revoke: 'Access revoked',
}

type Props = { access: WorkerAccess; refresh: () => void; checking: boolean }

export function WorkerAccessPanel({ access, refresh, checking }: Props) {
  const allowed = access.allowed ?? []
  const fields = [...(access.writableFields ?? []).map(key => fieldLabels[key]),
    ...(Object.keys(serviceLabels) as ServiceField[]).filter(key => allowed.includes(key)).map(key => serviceLabels[key])]
  return <Card role="region" aria-label="Project Worker access" className="mb-5">
    <CardHeader>
      <CardTitle className="flex flex-wrap items-center gap-2">
        <ShieldCheck className="size-4 text-muted-foreground" />
        <h2>Project Worker</h2>
        <Badge variant="outline">{checking ? 'Checking…' : status[access.state]}</Badge>
      </CardTitle>
      <CardAction>
        <Button variant="ghost" size="sm" disabled={checking} onClick={refresh}>
          <RefreshCw className={checking ? 'size-4 animate-spin' : 'size-4'} /> Refresh
        </Button>
      </CardAction>
    </CardHeader>
    <CardContent>
      {!checking && <dl className="grid gap-3 sm:grid-cols-2">
        <div><dt className="text-muted-foreground">Configuration</dt><dd>{access.runtimeWrite ?
          fields.join(', ') + (access.settingsRollback ? ' · Restore Worker limits' : '') +
            (allowed.includes('serviceRollback') ? ' · Restore service values' : '') : 'Read-only'}</dd></div>
        {allowed.includes('realtime.maxConcurrentUsers') && <div>
          <dt className="text-muted-foreground">Realtime limit recovery</dt>
          <dd>{allowed.includes('realtimeRecover') ? 'Automatic after a verified tenant rebuild' : 'Host approval required'}</dd>
        </div>}
        <div><dt className="text-muted-foreground">Functions runtime</dt><dd>{access.runtime === 'ready' ? 'Ready' : 'Not checked'}</dd></div>
        <div><dt className="text-muted-foreground">Function inventory</dt>
          <dd>{access.versions ? 'Names and release details' : access.list ? 'Names only' : 'No access'}</dd></div>
        <div><dt className="text-muted-foreground">Function releases</dt><dd>
          {[access.deploy && 'Deploy', access.rollback && 'Roll back', access.undoFirstDeploy && 'Undo first deployment',
            access.delete && 'Delete', allowed.includes('restore') && 'Restore', access.logs && 'Invocation logs'].filter(Boolean).join(' · ') || 'Read-only'}
        </dd></div>
        {access.variables && <div><dt className="text-muted-foreground">Function variables</dt><dd>
          {[allowed.includes('setVariable') && 'Set', allowed.includes('removeVariable') && 'Remove',
            allowed.includes('rollbackVariable') && 'Restore'].filter(Boolean).join(' · ')}
        </dd></div>}
        {allowed.some(k => k.endsWith('Dispatcher')) && <div><dt className="text-muted-foreground">Dispatcher permissions</dt>
          <dd>{[allowed.includes('enableDispatcher') && 'Enable', allowed.includes('restoreDispatcher') && 'Restore'].filter(Boolean).join(' · ')}</dd></div>}
      </dl>}
      <p className="mt-3 text-muted-foreground">Manage grants on the Installer host. Secret values are never displayed.</p>
      {access.revision > 0 && !checking && <p className="mt-1 text-xs text-muted-foreground">Permission revision {access.revision}</p>}
    </CardContent>
  </Card>
}

export function ProjectWorkerAccess({ projectId, revision, section, refreshing }: {
  projectId: string; revision: number; section: string; refreshing: boolean
}) {
  const client = useQueryClient()
  const query = useQuery({
    queryKey: ['worker-access', projectId],
    queryFn: () => apiFetch<WorkerAccess>('/api/projects/' + projectId + '/worker-access'),
    retry: false, gcTime: 0,
  })
  if (query.error) return <Alert variant="destructive">Worker access could not be verified. Configuration remains read-only.
    <Button variant="outline" size="sm" onClick={() => void query.refetch()}>Retry</Button></Alert>
  if (!query.data) return <p role="status">Checking project Worker access…</p>
  const access = query.data
  const head = access.change
  const refresh = () => {
    void query.refetch()
    void client.invalidateQueries({ queryKey: ['project-configuration', projectId] })
  }
  const checking = refreshing || query.fetchStatus !== 'idle'
  if (!checking && head && head.revision !== revision) return <Alert variant="destructive">
    Worker and project revisions differ. Refresh both before making changes.
    <Button variant="outline" size="sm" onClick={refresh}>Refresh</Button>
  </Alert>
  const prefix = section === 'general' ? 'auth' : section
  const fields = (Object.keys(serviceLabels) as ServiceField[]).filter(key => key.startsWith(prefix + '.') &&
    head?.services?.[key] && access.allowed?.includes(key))
  return <WorkerSession key={section} projectId={projectId} access={access} checking={checking}>
    <WorkerAccessPanel access={access} checking={checking} refresh={refresh} />
    <div hidden={checking}>
      {section === 'variables' && <WorkerEdge access={access} projectId={projectId} variablesOnly />}
      {fields.length > 0 && head && <section aria-label="Service settings" className="mb-5 rounded-lg border px-5 py-4 text-sm">
        <h2 className="font-medium">Approved settings · Revision {head.revision}</h2>
        {fields.map(key => <div key={key} className="mt-3 flex flex-wrap items-center gap-3">
          <span>{serviceLabels[key]}</span><strong className="mr-auto">{head.services?.[key]}</strong>
          <WorkerChange projectId={projectId} access={access} kind="service" name={key} />
          <WorkerChange projectId={projectId} access={access} kind="serviceRollback" name={key} />
        </div>)}
      </section>}
      {section === 'functions' && head && <section aria-label="Worker settings" className="mb-5 rounded-lg border px-5 py-4 text-sm">
        <h2 className="font-medium">Active Worker limits · Revision {head.revision}</h2>
        {(Object.keys(fieldLabels) as WorkerField[]).map(field => <div key={field} className="mt-3 flex flex-wrap items-center gap-3">
          <span>{fieldLabels[field]}</span><strong className="mr-auto">{head.values[field]}</strong>
          <WorkerChange projectId={projectId} access={access} kind="configure" name={field} />
          <WorkerChange projectId={projectId} access={access} kind="settingsRollback" name={field} />
        </div>)}
      </section>}
    </div>
  </WorkerSession>
}
