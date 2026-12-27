import { useQuery, useQueryClient } from '@tanstack/react-query'
import { RefreshCw, ShieldCheck } from 'lucide-react'
import { apiFetch } from '@/api/client'
import { Alert } from '@/components/ui/alert'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { WorkerChange, fieldLabels, type WorkerField } from './WorkerChange'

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
  change?: {
    head: string
    revision: number
    values: Record<WorkerField, number>
    previous: WorkerField[]
    undoFirst?: string
    budget?: { parallelism: number; idleMs: number; totalMs: number }
  }
  delete: false
  variables: false
  secrets: false
  logs: false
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
  return <section aria-label="Project Worker access" className="mb-5 rounded-lg border px-5 py-4 text-sm">
    <header className="flex flex-wrap items-center gap-2">
      <ShieldCheck className="size-4 text-muted-foreground" />
      <h2 className="font-medium">Project Worker</h2>
      <Badge variant="outline">{checking ? 'Checking…' : status[access.state]}</Badge>
      <Button className="ml-auto" variant="ghost" size="sm" disabled={checking} onClick={refresh}>
        <RefreshCw className={checking ? 'size-4 animate-spin' : 'size-4'} /> Refresh
      </Button>
    </header>
    {!checking && <dl className="mt-3 grid gap-3 sm:grid-cols-2">
      <div><dt className="text-muted-foreground">Configuration</dt><dd>{access.runtimeWrite ?
        access.writableFields.map(key => fieldLabels[key]).join(', ') + (access.settingsRollback ? ' · Restore allowed' : '') : 'Read-only'}</dd></div>
      <div><dt className="text-muted-foreground">Functions runtime</dt><dd>{access.runtime === 'ready' ? 'Ready' : 'Not checked'}</dd></div>
      <div><dt className="text-muted-foreground">Function inventory</dt>
        <dd>{access.versions ? 'Names and release details' : access.list ? 'Names only' : 'No access'}</dd></div>
      <div><dt className="text-muted-foreground">Function releases</dt><dd>
        {[access.deploy && 'Deploy', access.rollback && 'Roll back', access.undoFirstDeploy && 'Undo first deployment'].filter(Boolean).join(' · ') || 'Read-only'}
      </dd></div>
    </dl>}
    <p className="mt-3 text-muted-foreground">Deletion, logs, variables and secrets are disabled. Manage access with Installer on the host.</p>
    {access.revision > 0 && !checking && <p className="mt-1 text-xs text-muted-foreground">Permission revision {access.revision}</p>}
  </section>
}

export function ProjectWorkerAccess({ projectId, revision, settings = false }: { projectId: string; revision: number; settings?: boolean }) {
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
  if (!query.isFetching && head && head.revision !== revision) return <Alert variant="destructive">
    Worker and project revisions differ. Refresh both before making changes.
    <Button variant="outline" size="sm" onClick={refresh}>Refresh</Button>
  </Alert>
  return <>
    <WorkerAccessPanel access={access} checking={query.isFetching} refresh={refresh} />
    {settings && head && !query.isFetching && <section aria-label="Worker settings" className="mb-5 rounded-lg border px-5 py-4 text-sm">
      <h2 className="font-medium">Active Worker limits · Revision {head.revision}</h2>
      {(Object.keys(fieldLabels) as WorkerField[]).map(field => <div key={field} className="mt-3 flex flex-wrap items-center gap-3">
        <span>{fieldLabels[field]}</span><strong className="mr-auto">{head.values[field]}</strong>
        <WorkerChange projectId={projectId} access={access} kind="configure" name={field} />
        <WorkerChange projectId={projectId} access={access} kind="settingsRollback" name={field} />
      </div>)}
    </section>}
  </>
}
