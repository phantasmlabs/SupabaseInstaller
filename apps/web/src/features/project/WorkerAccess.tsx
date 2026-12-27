import { useQuery } from '@tanstack/react-query'
import { RefreshCw, ShieldCheck } from 'lucide-react'
import { apiFetch } from '@/api/client'
import { Alert } from '@/components/ui/alert'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'

export type WorkerAccess = {
  state: 'not-installed' | 'install' | 'names' | 'versions' | 'revoke'
  revision: number
  list: boolean
  versions: boolean
  runtime: 'ready' | 'unknown'
  runtimeWrite: false
  writableFields: []
  functionWrite: false
  deploy: false
  rollback: false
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
      <div><dt className="text-muted-foreground">Configuration</dt><dd>Read-only</dd></div>
      <div><dt className="text-muted-foreground">Functions runtime</dt><dd>{access.runtime === 'ready' ? 'Ready' : 'Not checked'}</dd></div>
      <div><dt className="text-muted-foreground">Function inventory</dt>
        <dd>{access.versions ? 'Names and release details' : access.list ? 'Names only' : 'No access'}</dd></div>
    </dl>}
    <p className="mt-3 text-muted-foreground">Deployments, rollbacks, deletion, logs, variables and secrets are disabled. Manage access with Installer on the host.</p>
    {access.revision > 0 && !checking && <p className="mt-1 text-xs text-muted-foreground">Permission revision {access.revision}</p>}
  </section>
}

export function ProjectWorkerAccess({ projectId }: { projectId: string }) {
  const query = useQuery({
    queryKey: ['worker-access', projectId],
    queryFn: () => apiFetch<WorkerAccess>('/api/projects/' + projectId + '/worker-access'),
    retry: false, gcTime: 0,
  })
  if (query.error) return <Alert variant="destructive">Worker access could not be verified. Configuration remains read-only.
    <Button variant="outline" size="sm" onClick={() => void query.refetch()}>Retry</Button></Alert>
  if (!query.data) return <p role="status">Checking project Worker access…</p>
  return <WorkerAccessPanel access={query.data} checking={query.isFetching} refresh={() => void query.refetch()} />
}
