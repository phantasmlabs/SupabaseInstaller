import { useQuery } from '@tanstack/react-query'
import { useState } from 'react'
import { Link } from 'react-router-dom'
import { apiFetch } from '@/api/client'
import { useClusterEdition, useHAPreflight } from '@/api/session'
import type { Project } from '@/api/types'
import { NotFoundPage } from '@/app/router'
import { PageHeader } from '@/components/app/PageHeader'
import { Button, buttonVariants } from '@/components/ui/button'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { ClusterBackupPolicy } from './ClusterBackupPolicy'
import { HANavigation } from './HANavigation'
import type { History } from './types'

type Snapshot = History & { reason: string; wal?: { state: string }; walUnavailable?: boolean }
const note = 'text-sm text-muted-foreground'
const pageSize = 6

function BackupRow({ project, native }: { project: Project; native: boolean }) {
  const path = '/projects/' + encodeURIComponent(project.id) + '/backups'
  const history = useQuery({
    queryKey: ['project', project.id, 'backups'],
    queryFn: ({ signal }) => apiFetch<Snapshot>('/api' + path, { signal }),
    retry: false, refetchOnWindowFocus: false,
    refetchInterval: q => q.state.data?.jobs.some(j => ['RUNNING', 'QUEUED'].includes(j.status)) ? 5000 : false,
  })
  const data = history.data
  const jobs = data?.jobs ?? []
  const verified = jobs.filter(j => j.status === 'SUCCEEDED' && j.backup?.projectId === project.id &&
    j.backup.backupId === j.operationId && /^[A-Za-z0-9_-]{1,128}$/.test(j.operationId) && Number.isFinite(Date.parse(j.backup.createdAt)))
    .sort((a, b) => Date.parse(b.backup!.createdAt) - Date.parse(a.backup!.createdAt))
  const local = verified.find(j => j.scope === 'local' && j.backup?.scope === 'local' && j.backup.revision === project.configurationRevision)
  const database = verified.find(j => !j.scope && !j.backup?.scope)
  const active = jobs.find(j => ['RUNNING', 'QUEUED'].includes(j.status))
  const time = (job?: History['jobs'][number]) => job?.backup ? new Date(job.backup.createdAt).toLocaleString() : 'None recorded'
  return <Card aria-label={project.name}>
    <CardHeader className="flex flex-wrap items-center justify-between gap-2">
      <CardTitle>{project.name}</CardTitle>
      <Link to={path} className={buttonVariants({ variant: 'outline', size: 'sm' })}>Manage backups</Link>
    </CardHeader>
    <CardContent className="space-y-3 text-sm">
      {history.isError ? <div role="alert">Backup history unavailable. <Button size="sm" variant="ghost" onClick={() => void history.refetch()}>Retry</Button></div>
        : !data ? <p role="status">Checking backup history…</p> : <>
          <dl className="grid gap-3 sm:grid-cols-3">
            <div><dt className={note}>Latest database backup</dt><dd>{time(database)}</dd></div>
            <div><dt className={note}>Local point · revision {project.configurationRevision}</dt><dd>{time(local)}</dd></div>
            <div><dt className={note}>WAL archive</dt><dd>{data.walUnavailable ? 'Unavailable' : data.wal?.state ?? 'No report'}</dd></div>
          </dl>
          {active && <p role="status">Backup {active.operationId} · {active.status}</p>}
          {jobs[0]?.status === 'FAILED' && <p role="alert">The latest backup failed. Review the operation before migrating.</p>}
          {!data.enabled && <p className={note}>Backup creation unavailable · {data.reason}</p>}
          {native && local && !active && <Link className={buttonVariants({ size: 'sm' })} to="/ha/preflight"
            state={{ recovery: { id: project.id, revision: project.configurationRevision, point: local.operationId } }}>
            Review migration source
          </Link>}
        </>}
    </CardContent>
  </Card>
}

export function HABackupsPage() {
  const enabled = useClusterEdition()
  const native = useHAPreflight()
  const [page, setPage] = useState(0)
  const query = useQuery({ queryKey: ['projects'], queryFn: ({ signal }) => apiFetch<{ projects: Project[] }>('/api/projects', { signal }), enabled, retry: false })
  if (!enabled) return <NotFoundPage />
  const projects = (query.data?.projects ?? []).filter(p => p.deployment?.mode !== 'ha')
  const pages = Math.max(1, Math.ceil(projects.length / pageSize))
  const index = Math.min(page, pages - 1)
  return <main className="page min-w-0 space-y-5 [overflow-wrap:anywhere]" data-density="dashboard">
    <HANavigation />
    <PageHeader eyebrow="Data protection" title="Backups"
      description={native ? "Review the last 50 jobs per standalone server. Only local recovery points matching the current configuration can be used for cluster preflight." : "Review the last 50 jobs per standalone server."} />
    {native && <ClusterBackupPolicy />}
    {query.isError ? <div role="alert">Projects unavailable. <Button variant="outline" onClick={() => void query.refetch()}>Retry</Button></div>
      : query.isPending ? <p role="status">Loading projects…</p>
      : !projects.length ? <p>No standalone servers.</p>
      : projects.slice(index * pageSize, (index + 1) * pageSize).map(p => <BackupRow key={p.id} project={p} native={native} />)}
    {pages > 1 && <div className="flex items-center gap-3">
      <Button variant="outline" disabled={!index} onClick={() => setPage(index - 1)}>Previous</Button>
      <span>{index + 1} / {pages}</span>
      <Button variant="outline" disabled={index + 1 === pages} onClick={() => setPage(index + 1)}>Next</Button>
    </div>}
    <p className={note}>Manager metadata and HA cluster data require separate backups. A recorded job does not verify the contents of an off-site copy.</p>
  </main>
}
