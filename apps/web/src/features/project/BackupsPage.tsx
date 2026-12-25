import { Recovery, useRecovery } from './Recovery'
import { ClusterAlerts } from '../ha/ClusterOperations'
import { BackupEditor } from '../ha/ClusterBackupPolicy'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { CheckCircle2, ChevronDown, Clock3, DatabaseBackup, LockKeyhole, RefreshCw } from 'lucide-react'
import { useEffect, useState } from 'react'
import { useParams } from 'react-router-dom'
import { apiFetch } from '@/api/client'
import { AsyncState } from '@/components/app/AsyncState'
import { CopyButton } from '@/components/app/CopyButton'
import { PageHeader } from '@/components/app/PageHeader'
import { Alert, AlertDescription, AlertTitle } from '@/components/ui/alert'
import { AlertDialog, AlertDialogAction, AlertDialogCancel, AlertDialogContent, AlertDialogDescription, AlertDialogFooter, AlertDialogHeader, AlertDialogTitle } from '@/components/ui/alert-dialog'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardContent, CardHeader } from '@/components/ui/card'
import { Checkbox } from '@/components/ui/checkbox'
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from '@/components/ui/collapsible'
import { Spinner } from '@/components/ui/spinner'

type BackupAssets = {
  sha256: string
  bytes: number
  files: number
  objects: number
  objectBytes: number
  functions: number
}

type DatabaseBackup = {
  scope?: 'local'
  coordinateStorage?: boolean
  storageLockMs?: number
  assets?: BackupAssets
  backupId: string
  projectId: string
  slug: string
  revision: number
  format: 'postgres17-base-v1'
  createdAt: string
  postgresVersion: number
  imageId: string
  templateSha256: string
  systemId: string
  timeline: number
  startLsn: string
  endLsn: string
  bytes: number
  sha256: string
}

type BackupJob = {
  scope?: 'local' | 'joint' | 'jointRestore'
  point?: string
  target?: string
  objects?: number
  coordinateStorage?: boolean
  operationId: string
  verified?: boolean
  backupId?: string
  status: 'QUEUED' | 'RUNNING' | 'SUCCEEDED' | 'FAILED'
  createdAt: string
  finishedAt?: string
  failure?: string
  backup?: DatabaseBackup
}

type WalRetention = {
  state: 'reserved' | 'at_risk' | 'lost' | 'unavailable'
  limitBytes?: number
  safeBytes?: number
  restartLsn?: string
}

type WalArchive = {
  backupId: string
  projectId: string
  slug: string
  state: 'waiting' | 'archived' | 'lagging' | 'gap' | 'unavailable' | 'stale'
  timeline: number
  segments: number
  startLsn: string
  endLsn?: string
  checkedAt: string
  lastArchivedAt?: string
  retention?: WalRetention
}

type BackupHistory = {
  alerts?:string[]
  drill?:{status:string;startedAt:string;verifiedAt?:string;rpoSeconds?:number;rtoSeconds?:number;withinObjectives?:boolean}
  jointEnabled?: boolean
  jointRestoreEnabled?: boolean
  recovery?: boolean
  restoreCopy?: boolean
  enabled: boolean
  localPointEnabled?: boolean
  storageCoordinationEnabled?: boolean
  reason: 'ready' | 'disabled' | 'remote' | 'not_running' | 'unavailable'
  jobs: BackupJob[]
  wal?: WalArchive
  walUnavailable?: boolean
}

type BackupRequest = { scope: 'joint' } | { scope: 'jointRestore'; point: string } | { scope?: never; coordinateStorage?: never } | { scope: 'local'; coordinateStorage?: true }

const archiveStates = {
  waiting: ['Waiting', 'Waiting for the first completed WAL segment.'],
  archived: ['Archived', 'The local collector has archived completed WAL segments.'],
  lagging: ['Lagging', 'Some completed WAL segments are pending collection.'],
  gap: ['Gap', 'Check for missing WAL segments and create a new base backup.'],
  unavailable: ['Unavailable', 'Check the local WAL collector and its repository.'],
  stale: ['Stale', 'The archive check timed out. These are the last recorded values.'],
}

const retentionStates = {
  reserved: ['Reserved', 'PostgreSQL retained the WAL required by this slot at the last check.'],
  at_risk: ['At risk', 'The slot had little headroom or PostgreSQL could no longer guarantee retention.'],
  lost: ['Lost', 'The slot lost required WAL. Collection alone cannot confirm recovery coverage.'],
  unavailable: ['Unavailable', 'PostgreSQL cannot confirm retention or the slot has no finite limit.'],
}

const limitations = {
  disabled: {
    title: 'Backups are not configured',
    message: <>Use <code>--backup-root</code> and <code>--backup-key-file</code> on the host running this project, with the Manager installer or the runtime Agent installer.</>,
  },
  remote: {
    title: 'Read-only backup history',
    message: 'This project runs on a remote node. Connect its runtime Agent in cluster mode to use the node repository.',
  },
  not_running: {
    title: 'Project database is not running',
    message: 'Make sure PostgreSQL is enabled and the project is running before creating a backup.',
  },
  unavailable: {
    title: 'Backup service unavailable',
    message: "Check the project’s host and backup repository, then refresh the history.",
  },
}

function inProgress(job: BackupJob) {
  return job.status === 'QUEUED' || job.status === 'RUNNING'
}

function isLocalPoint(job: BackupJob) {
  return job.scope === 'local' || job.backup?.scope === 'local'
}

function scopeLabel(job: BackupJob) {
  if (job.scope === 'joint') return 'Joint recovery point'
  if (job.scope === 'jointRestore') return 'Isolated joint restore'
  return isLocalPoint(job) ? 'Local recovery point' : 'Database backup'
}

function validAssets(assets?: BackupAssets) {
  if (!assets || typeof assets.sha256 !== 'string' || !/^[a-f0-9]{64}$/.test(assets.sha256)) return false
  const { bytes, files, objects, objectBytes, functions } = assets
  return [bytes, files, objects, objectBytes, functions].every(n => Number.isSafeInteger(n) && n >= 0)
    && bytes > 0 && files > 0 && files >= objects + functions && (objects > 0 || objectBytes === 0)
}

function validStorageEvidence(job: BackupJob) {
  const duration = job.backup?.storageLockMs
  if (job.coordinateStorage !== true && job.backup?.coordinateStorage !== true) return duration === undefined
  return isLocalPoint(job) && job.coordinateStorage === true && job.backup?.coordinateStorage === true
    && typeof duration === 'number' && Number.isInteger(duration) && duration >= 1 && duration <= 300_000
}

function verified(job: BackupJob): job is BackupJob & { backup: DatabaseBackup } {
  return job.status === 'SUCCEEDED' && Boolean(job.backup) && validStorageEvidence(job)
    && (!isLocalPoint(job) || validAssets(job.backup?.assets))
}

export function BackupsPage() {
  const { projectId = '' } = useParams()
  // An accepted operation and any mutation error belong to a single project.
  return <ProjectBackups key={projectId} projectId={projectId} />
}

function ProjectBackups({ projectId }: { projectId: string }) {
  const client = useQueryClient()
  const queryKey = ['project', projectId, 'backups']
  const path = `/api/projects/${encodeURIComponent(projectId)}/backups`
  const create = useMutation({
    mutationFn: (request: BackupRequest) => apiFetch<{ projectId: string; operationId: string }>(path, {
      method: 'POST', body: JSON.stringify(request),
    }),
    retry: false,
    networkMode: 'always',
    // Also refresh on a conflict or an ambiguous network failure. Never
    // automatically resubmit a request the Manager may have accepted.
    onSettled: () => client.invalidateQueries({ queryKey, exact: true }),
  })
  const submitted = create.data?.operationId
  const awaitingStatus = (jobs: BackupJob[]) => Boolean(submitted && !jobs.some(job => job.operationId === submitted))
  const history = useQuery({
    queryKey,
    queryFn: ({ signal }) => apiFetch<BackupHistory>(path, { signal }),
    staleTime: 0,
    retry: false,
    networkMode: 'always',
    refetchInterval: query => {
      const data = query.state.data
      const jobs = data?.jobs ?? []
      if (jobs.some(inProgress) || awaitingStatus(jobs)) return 2_000
      return data?.wal || data?.walUnavailable ? 15_000 : false
    },
  })

  const data = history.data
  const jobs = data?.jobs ?? []
  const ready = data?.enabled && data.reason === 'ready'
  const limit = data && !ready ? limitations[data.reason === 'ready' ? 'unavailable' : data.reason] : undefined
  const waiting = awaitingStatus(jobs)
  // Once the job appears, history owns its status. Its eventual departure
  // from the 50 most recent jobs must not restart submission polling.
  const resetSubmission = create.reset
  useEffect(() => {
    if (submitted && !waiting) resetSubmission()
  }, [submitted, waiting, resetSubmission])
  const activeJob = jobs.find(inProgress)
  const managed = !!data?.recovery
  const recovery = useRecovery(projectId, managed)
  const busy = create.isPending || waiting || Boolean(activeJob)
  const localBusy = activeJob ? isLocalPoint(activeJob) : busy && create.variables?.scope === 'local'
  const canCreate = ready && !history.isError && !history.isFetching && !busy
  const joint = projectId.startsWith('ha.k3s-') && data?.jointEnabled === true
  const jointDisabled = !canCreate || (managed && (!recovery.query.data || recovery.busy))
  const localEnabled = data?.localPointEnabled === true
  const localUnsupported = data?.localPointEnabled === false
  // Losing this capability closes the confirmation. A temporary history
  // refresh only disables it, so ordinary polling preserves the user's choice.
  const coordinationEnabled = localEnabled && data?.storageCoordinationEnabled === true && ready === true && !history.isError && !busy
  const walUnavailable = data?.walUnavailable || Boolean(data?.wal && data.wal.projectId !== projectId)

  return <main className="page grid min-w-0 gap-6 [overflow-wrap:anywhere]" data-density="dashboard">
    <PageHeader
      title="Backups"
      className="flex-wrap [&>[data-slot=page-header-actions]]:max-w-full [&>[data-slot=page-header-actions]]:flex-wrap"
      description={joint ? 'Create PostgreSQL backups or coordinated recovery points for this cluster.' : localEnabled ? 'Create and review database backups and local recovery points.' : 'Create and review PostgreSQL base backups for this project.'}
      actions={<>
        <Button variant="outline" size="icon-lg" aria-label="Refresh backup history" disabled={history.isFetching} onClick={() => { if (managed) void recovery.query.refetch(); void history.refetch() }}>
          <RefreshCw aria-hidden="true" className={history.isFetching ? 'animate-spin' : undefined} />
        </Button>
        <Button size="lg" disabled={managed ? busy || !recovery.query.data || recovery.busy : !canCreate} onClick={() => managed ? recovery.change.mutate({ Action: 'backup' }) : create.mutate({})}>
          {busy && !localBusy ? <Spinner aria-hidden="true" /> : <DatabaseBackup aria-hidden="true" />}
          Create backup
        </Button>
        {joint && <JointAction disabled={jointDisabled} submit={() => create.mutate({ scope: 'joint' })} />}
        {(localEnabled || localUnsupported) && <LocalPointAction
          key={coordinationEnabled ? 'coordination' : 'plain'} coordinationEnabled={coordinationEnabled}
          disabled={!canCreate || !localEnabled} busy={localBusy} unsupported={localUnsupported}
          onConfirm={coordinateStorage => create.mutate(coordinateStorage ? { scope: 'local', coordinateStorage: true } : { scope: 'local' })}
        />}
      </>}
    />
    {managed && <Recovery model={recovery} />}
    {!managed && /^ha\.[a-f0-9]{32}$/.test(projectId) && <details><summary>Daily PostgreSQL backup</summary><BackupEditor id={projectId.slice(3)} /></details>}
    {history.isLoading && <AsyncState variant="loading" />}
    {history.isError && <AsyncState variant="error"
      title={data ? 'Could not refresh backup history' : 'Could not load backup history'}
      description={<>{data && 'Showing the last available records. '}{history.error.message}</>}
      onRetry={() => void history.refetch()}
    />}
    {create.isError && <Alert variant="destructive">
      <AlertTitle>{create.variables?.scope === 'local' ? 'Could not create local recovery point' : create.variables?.scope === 'jointRestore' ? 'Could not start isolated restore' : 'Could not start backup'}</AlertTitle>
      <AlertDescription>{create.error.message}</AlertDescription>
    </Alert>}
    {!managed && limit && !history.isError && <Alert role="status">
      <AlertTitle>{limit.title}</AlertTitle>
      <AlertDescription>{limit.message}</AlertDescription>
    </Alert>}
    {localUnsupported && <p className="text-muted-foreground" id="local-point-limit">
      This project does not support local recovery points.
    </p>}
    {data && (joint || !managed || !projectId.startsWith('ha.')) && <>
      <ClusterAlerts codes={data.alerts}/>
      {data.drill && <section className="rounded-lg border p-4 text-sm"><strong>Latest isolated restore drill</strong> · {data.drill.status} · <Timestamp value={data.drill.verifiedAt??data.drill.startedAt}/>
        {data.drill.status==='VERIFIED' && <p>RPO {data.drill.rpoSeconds} s · RTO {data.drill.rtoSeconds} s · {data.drill.withinObjectives?'Within objectives':'Review objectives'}</p>}</section>}
      {projectId.startsWith('ha.') ? <ClusterBackupSummary latest={jobs.find(j => (j.status === 'SUCCEEDED' && j.verified && j.backupId) || (j.scope === 'joint' && jointReceipt(j)))} /> : <BackupSummary latest={jobs.find(verified)} showLocal={localEnabled || jobs.some(isLocalPoint)} wal={data.wal} walUnavailable={walUnavailable} />}
      <Card className="min-w-0 gap-0 py-0">
        <CardHeader className="border-b pt-5">
          <h2 className="font-heading font-semibold">{managed ? 'Original repository' : 'Backup history'}</h2>
          <p className="text-muted-foreground">The 50 most recent requests, newest first.</p>
        </CardHeader>
        <CardContent className="min-w-0 px-0">
          <div role="status" aria-live="polite">
            {(waiting || create.isPending) && <p className="flex items-center gap-2 px-5 py-4 text-muted-foreground">
              <Spinner aria-hidden="true" />{waiting ? 'Request accepted. Waiting for backup status…' : 'Submitting backup request…'}
            </p>}
            {jobs.length > 0 && <span className="sr-only">Latest request {scopeLabel(jobs[0])} · {jobStatus(jobs[0])}</span>}
          </div>
          {jobs.length ? <ol className="divide-y divide-border">
            {jobs.map(job => <BackupRow key={job.operationId} job={job}
              restoreJoint={joint && data.jointRestoreEnabled ? point => create.mutate({ scope: 'jointRestore', point }) : undefined}
              jointDisabled={jointDisabled} restorePath={data.restoreCopy ? path : undefined} />)}
          </ol> : !busy && <AsyncState className="px-5" variant="empty" title="No backup jobs yet"
            description={ready ? 'Create your first backup to see its status and verification details here.' : undefined}
          />}
        </CardContent>
      </Card>
    </>}
  </main>
}

function LocalPointAction({ disabled, busy, unsupported, coordinationEnabled, onConfirm }: {
  disabled: boolean
  busy: boolean
  unsupported: boolean
  coordinationEnabled: boolean
  onConfirm: (coordinateStorage: boolean) => void
}) {
  const [open, setOpen] = useState(false)
  const [coordinateStorage, setCoordinateStorage] = useState(false)
  function changeOpen(next: boolean) {
    setOpen(next)
    setCoordinateStorage(false)
  }
  return <>
    <Button size="lg" variant="outline" disabled={disabled} aria-haspopup="dialog"
      aria-describedby={unsupported ? 'local-point-limit' : undefined} onClick={() => changeOpen(true)}>
      {busy && <Spinner aria-hidden="true" />}Create local recovery point
    </Button>
    <AlertDialog open={open} onOpenChange={changeOpen}>
      <AlertDialogContent className="max-h-[90dvh] overflow-y-auto data-[size=default]:sm:max-w-md">
        <AlertDialogHeader>
          <AlertDialogTitle>Create a local recovery point?</AlertDialogTitle>
          <AlertDialogDescription>
            {coordinateStorage
              ? 'Use a maintenance window. Pause object uploads and direct file writes that bypass PostgreSQL. Let in-flight writes finish and keep writes paused until the job ends.'
              : 'Use a maintenance window. Pause external writes to Storage and its database records, let in-flight object writes finish and keep writes paused until the job ends.'}
          </AlertDialogDescription>
        </AlertDialogHeader>
        <div className="space-y-3 text-sm">
          {coordinationEnabled && <div className="space-y-2 rounded-lg border p-3">
            <div className="flex items-start gap-2">
              <Checkbox id="coordinate-storage" className="mt-0.5" checked={coordinateStorage} onCheckedChange={setCoordinateStorage}
                disabled={disabled} aria-describedby="coordinate-storage-help" />
              <label htmlFor="coordinate-storage" className="cursor-pointer font-medium">Coordinate Storage metadata writes</label>
            </div>
            <p id="coordinate-storage-help" className="text-muted-foreground">
              {coordinateStorage
                ? <>During database capture and while sealing local files, PostgreSQL blocks metadata writes to <code>storage.objects</code> and <code>storage.buckets</code> for up to 5 minutes. These writes may wait or time out. Reads and work on other tables continue.</>
                : 'Temporarily block writes to two Storage tables for up to 5 minutes.'}
            </p>
          </div>}
          <p>{coordinateStorage ? 'Storage stays online and still accepts uploads.' : 'Services stay online.'} Detected changes to objects or runtime files cause the job to fail.</p>
          <p>Includes PostgreSQL, <code>db-config</code>, local file-based Storage objects, current and previous Edge Function releases, and the runtime environment.</p>
          <p className="text-muted-foreground">Excludes S3 and R2 objects, Manager data and host TLS certificates. Traffic stays on the current system.</p>
        </div>
        <AlertDialogFooter>
          <AlertDialogCancel>Cancel</AlertDialogCancel>
          <AlertDialogAction disabled={disabled} onClick={() => {
            if (disabled || (coordinateStorage && !coordinationEnabled)) return
            changeOpen(false)
            onConfirm(coordinateStorage)
          }}>Create recovery point</AlertDialogAction>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>
  </>
}

function ClusterBackupSummary({latest}: {latest?: BackupJob}) {
  return <Card><CardContent className="space-y-2">
    <h2 className="font-semibold">Last verified backup</h2>
    {latest ? <p><Timestamp value={latest.target ?? latest.finishedAt ?? latest.createdAt} /> · <code>{latest.point ?? latest.backupId}</code></p> : <p>None in recent history</p>}
    <p className="text-muted-foreground">{latest?.scope === 'joint'
      ? 'PostgreSQL, versioned Storage objects, Edge Functions, Manager and encrypted credentials.'
      : 'PostgreSQL base backup and required WAL. Storage objects and function code are separate.'}</p>
  </CardContent></Card>
}

function BackupSummary({ latest, showLocal, wal, walUnavailable }: {
  latest?: BackupJob & { backup: DatabaseBackup }
  showLocal: boolean
  wal?: WalArchive
  walUnavailable?: boolean
}) {
  return <Card>
    <CardContent className="grid gap-5 md:grid-cols-[minmax(0,1fr)_minmax(0,2fr)]">
      <section className="space-y-2">
        <h2 className="flex items-center gap-2 font-heading font-semibold">
          {latest ? <CheckCircle2 aria-hidden="true" className="size-4 text-primary" /> : <Clock3 aria-hidden="true" className="size-4 text-muted-foreground" />}
          Last verified backup
        </h2>
        {latest ? <>
          <p>{scopeLabel(latest)}</p>
          <p className="font-medium">{latest.finishedAt ? <Timestamp value={latest.finishedAt} /> : 'Verification time unavailable'}</p>
          <p className="text-muted-foreground">{backupSizeAndVersion(latest.backup)}{isLocalPoint(latest) && ' database'}</p>
        </> : <p className="text-muted-foreground">None in recent history</p>}
      </section>
      <section className="space-y-2 border-t pt-5 md:border-t-0 md:border-l md:pt-0 md:pl-5">
        <div className="flex flex-wrap items-center gap-2">
          <h2 className="font-heading font-semibold">Backup scope</h2>
          <Badge variant="outline"><LockKeyhole aria-hidden="true" />Encrypted</Badge>
          <Badge variant="outline">Manual retention</Badge>
        </div>
        <p>Database backups include PostgreSQL, <code>db-config</code> and the WAL required for this base backup.</p>
        <p className="text-muted-foreground">
          {showLocal
            ? 'Local recovery points also include file-based Storage objects, current and previous Edge Function releases, and the runtime environment. WAL archiving only applies to database backups.'
            : 'Storage objects and Edge Functions are excluded.'} A restore drill is still required to test recovery.
        </p>
        {walUnavailable ? <p role="status">WAL archive status unavailable</p> : !wal &&
          <p className="text-muted-foreground">An administrator can manually enable WAL archiving for a verified database backup.</p>}
      </section>
    </CardContent>
    {wal && !walUnavailable && <CardContent><ArchiveStatus wal={wal} /></CardContent>}
  </Card>
}

function ArchiveStatus({ wal }: { wal: WalArchive }) {
  const [label, detail] = archiveStates[wal.state]
  const warning = wal.state === 'gap' || wal.state === 'unavailable'
  return <section aria-labelledby="wal-archive-title" className="space-y-3 border-t pt-5">
    <div className="flex flex-wrap items-center gap-2">
      <h2 id="wal-archive-title" className="font-heading font-semibold">WAL archive</h2>
      <Badge role="status" variant={warning ? 'destructive' : 'secondary'}
        className={wal.state === 'archived' ? 'bg-primary/10 text-primary' : undefined}>{label}</Badge>
      <p className={warning ? 'text-destructive' : 'text-muted-foreground'}>{detail}</p>
    </div>
    <dl className="grid min-w-0 grid-cols-2 gap-x-4 gap-y-3 text-xs sm:grid-cols-4 [&_dd]:mt-1 [&_dt]:text-muted-foreground">
      <div className="col-span-2"><dt>Base backup ID</dt><dd><code>{wal.backupId}</code></dd></div>
      <div><dt>Last checked</dt><dd><Timestamp value={wal.checkedAt} /></dd></div>
      <div><dt>Last archived</dt><dd>{wal.lastArchivedAt ? <Timestamp value={wal.lastArchivedAt} /> : 'Not recorded'}</dd></div>
      <div><dt>Timeline</dt><dd>{wal.timeline}</dd></div>
      <div><dt>Archived segments</dt><dd>{wal.segments.toLocaleString('en')}</dd></div>
      <div><dt>Start LSN</dt><dd><code>{wal.startLsn}</code></dd></div>
      <div><dt>End LSN (exclusive)</dt><dd>{wal.endLsn ? <code>{wal.endLsn}</code> : 'Not recorded'}</dd></div>
    </dl>
    <p className="text-xs text-muted-foreground">These LSN boundaries describe collected WAL segments. They cannot establish a point-in-time recovery (PITR) window.</p>
    {wal.retention && <SlotRetention retention={wal.retention} stale={wal.state === 'stale'} />}
  </section>
}

function SlotRetention({ retention, stale }: { retention: WalRetention; stale: boolean }) {
  const { state, limitBytes, safeBytes, restartLsn } = retention
  const [label, detail] = retentionStates[state]
  const warning = state === 'at_risk' || state === 'lost'
  return <section aria-labelledby="wal-slot-title" className="space-y-3 rounded-md bg-muted/50 p-3 text-xs">
    <div className="flex flex-wrap items-center gap-2">
      <h3 id="wal-slot-title" className="text-[13px] font-semibold">Physical replication slot</h3>
      <Badge role="status" variant={warning ? 'destructive' : 'outline'}>
        {stale && 'Last reported · '}{label}
      </Badge>
      <p className={warning ? 'text-destructive' : 'text-muted-foreground'}>
        {stale && 'Current retention is unknown. '}{detail}
      </p>
    </div>
    <dl className="grid min-w-0 grid-cols-2 gap-3 sm:grid-cols-3 [&_dd]:mt-1 [&_dt]:text-muted-foreground">
      <div><dt>Retention limit</dt><dd>{limitBytes === undefined ? 'Not reported' : formatBytes(limitBytes)}</dd></div>
      <div><dt>Estimated WAL headroom</dt><dd>{safeBytes === undefined ? 'Not reported' : formatBytes(safeBytes)}</dd></div>
      <div><dt>Restart LSN</dt><dd>{restartLsn ? <code>{restartLsn}</code> : 'Not reported'}</dd></div>
    </dl>
    <p className="text-muted-foreground">PostgreSQL estimates how much more WAL can be written before the slot is at risk. Free disk space is measured separately.</p>
  </section>
}

function jointReceipt(job: BackupJob) {
  return job.status === 'SUCCEEDED' && job.verified && job.point && /^[a-f0-9]{32}$/.test(job.point)
    && (job.scope === 'jointRestore' || (job.scope === 'joint' && job.operationId === job.point))
    && job.target && Number.isFinite(Date.parse(job.target)) && Number.isSafeInteger(job.objects) && job.objects! >= 0
}

function JointAction({ point, disabled, submit }: { point?: string; disabled: boolean; submit: () => void }) {
  const [open, setOpen] = useState(false)
  return <>
    <Button size={point ? 'sm' : 'lg'} variant="outline" disabled={disabled} aria-haspopup="dialog" onClick={() => setOpen(true)}>
      {point ? 'Restore isolated copy' : 'Create joint recovery point'}
    </Button>
    <AlertDialog open={open} onOpenChange={setOpen}>
      <AlertDialogContent>
        <AlertDialogHeader>
          <AlertDialogTitle>{point ? 'Restore an isolated copy?' : 'Create a joint recovery point?'}</AlertDialogTitle>
          <AlertDialogDescription>
            {point ? <>Restore <code>{point}</code> to the configured recovery node and empty bucket. The database stays read-only. Live traffic and project data stay on the source.</>
              : 'Capture PostgreSQL, versioned Storage objects, Edge Functions, Manager and encrypted credentials. Manager pauses catalog writes and PostgreSQL blocks table writes for up to 30 seconds at the recovery point. Writes resume automatically and requests may time out.'}
          </AlertDialogDescription>
        </AlertDialogHeader>
        {!point && <p className="text-sm">Use a maintenance window. Keep direct bucket writes, schema changes and external deployments paused. Conflicting changes stop the backup.</p>}
        <AlertDialogFooter>
          <AlertDialogCancel>Cancel</AlertDialogCancel>
          <AlertDialogAction disabled={disabled} onClick={() => { if (!disabled) { setOpen(false); submit() } }}>
            {point ? 'Start isolated restore' : 'Create recovery point'}
          </AlertDialogAction>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>
  </>
}

function jobStatus(job: BackupJob) {
  if (job.scope === 'joint' || job.scope === 'jointRestore') {
    if (job.status === 'SUCCEEDED') return jointReceipt(job) ? 'Verified' : 'Receipt unavailable'
  }
  if (job.status === 'SUCCEEDED' && job.verified && job.backupId) return 'Verified'
  if (verified(job)) return 'Verified'
  if (job.status === 'SUCCEEDED' && !validStorageEvidence(job)) return 'Storage coordination unverified'
  if (job.status === 'SUCCEEDED' && isLocalPoint(job)) return 'Local assets unverified'
  return { QUEUED: 'Queued', RUNNING: 'Running', FAILED: 'Failed', SUCCEEDED: 'Manifest unavailable' }[job.status]
}

function BackupRow({ job, restorePath, restoreJoint, jointDisabled }: {
  job: BackupJob; restorePath?: string; restoreJoint?: (point: string) => void; jointDisabled: boolean
}) {
  const complete = verified(job)
  const local = isLocalPoint(job)
  return <li className="min-w-0 space-y-2 px-5 py-4">
    <div className="flex flex-wrap items-center gap-x-3 gap-y-2">
      <span className="font-medium">{scopeLabel(job)}</span>
      <Badge variant={jobStatus(job) !== 'Verified' && !inProgress(job) ? 'destructive' : 'secondary'} className={complete ? 'bg-primary/10 text-primary' : undefined}>
        {complete && <CheckCircle2 aria-hidden="true" />}
        {inProgress(job) && <Clock3 aria-hidden="true" />}
        {jobStatus(job)}
      </Badge>
      <span><span className="sr-only">Requested </span><Timestamp value={job.createdAt} /></span>
      {complete && <span className="text-muted-foreground">{backupSizeAndVersion(job.backup)}{local && ' database'}</span>}
    </div>
    {jointReceipt(job) && <>
      <p>Recovery time <Timestamp value={job.target!} /> · {job.objects} Storage objects</p>
      <p className="text-xs text-muted-foreground">Point <code>{job.point}</code></p>
      {job.scope === 'joint' && restoreJoint && <JointAction disabled={jointDisabled} point={job.point} submit={() => restoreJoint(job.point!)} />}
      {job.scope === 'jointRestore' && <p>The copy is isolated. Review the host receipt before any cutover.</p>}
    </>}
    {complete && restorePath && <OriginalRestore url={restorePath + "/" + job.backup.backupId + "/restore-copy"} />}
    {complete ? <Manifest job={job} /> : <>
      {job.verified && job.backupId && <p>Backup <code>{job.backupId}</code></p>}
      <p className="text-xs text-muted-foreground">Operation ID <code>{job.operationId}</code></p>
      {job.coordinateStorage === true && <p className="text-xs text-muted-foreground">Storage coordination requested</p>}
      {job.status === 'FAILED' && <p className="text-destructive">{job.failure || (job.scope === 'jointRestore' ? 'Restore stopped. Keep any partial copy isolated and review the host receipt.' : 'The backup could not be verified.')}</p>}
      {job.status === 'SUCCEEDED' && !validStorageEvidence(job) && <p className="text-destructive">The Storage lock evidence is missing or inconsistent.</p>}
      {local && job.status === 'SUCCEEDED' && !validAssets(job.backup?.assets) && <p className="text-destructive">The local asset manifest is missing or invalid.</p>}
    </>}
  </li>
}

function Manifest({ job }: { job: BackupJob & { backup: DatabaseBackup } }) {
  const { backup, finishedAt } = job
  const assets = isLocalPoint(job) ? backup.assets : undefined
  const fields = [
    ['Scope', scopeLabel(job)],
    ['Backup created', <Timestamp value={backup.createdAt} />],
    ['Verified', finishedAt ? <Timestamp value={finishedAt} /> : 'Time unavailable'],
    ['Project', backup.slug],
    ['Project ID', backup.projectId],
    ['Configuration revision', backup.revision],
    ['Format', backup.format],
    ['PostgreSQL version', postgresVersion(backup.postgresVersion)],
    ['Database archive bytes', backup.bytes.toLocaleString('en')],
    ['System ID', backup.systemId],
    ['Timeline', backup.timeline],
    ['WAL start LSN', backup.startLsn],
    ['WAL end LSN', backup.endLsn],
    ['Image ID', backup.imageId],
    ['Template SHA-256', backup.templateSha256],
    ['Database SHA-256', backup.sha256],
    ...(backup.coordinateStorage === true && backup.storageLockMs !== undefined ? [
      ['Storage coordination', 'Metadata writes blocked'],
      ['Storage lock duration', `${backup.storageLockMs.toLocaleString('en')} ms`],
    ] : []),
    ...(assets ? [
      ['Asset archive bytes', assets.bytes.toLocaleString('en')],
      ['Asset SHA-256', assets.sha256],
      ['Files', assets.files.toLocaleString('en')],
      ['Storage objects', assets.objects.toLocaleString('en')],
      ['Storage object bytes', assets.objectBytes.toLocaleString('en')],
      ['Edge Functions', assets.functions.toLocaleString('en')],
    ] : []),
  ] as const
  return <Collapsible>
    {assets && <p className="mb-2 text-xs text-muted-foreground">
      {formatBytes(assets.bytes)} asset archive · {countLabel(assets.files, 'file')} · {countLabel(assets.objects, 'object')} ({formatBytes(assets.objectBytes)}) · {countLabel(assets.functions, 'function')}
      {backup.coordinateStorage === true && ' · Storage metadata writes coordinated'}
    </p>}
    <div className="flex flex-wrap items-center justify-between gap-2">
      <div className="flex min-w-0 items-center gap-2 text-xs">
        <span className="shrink-0 text-muted-foreground">Backup ID</span>
        <code id={`backup-${backup.backupId}`} className="min-w-0">{backup.backupId}</code>
        <CopyButton value={backup.backupId} label="Backup ID" />
      </div>
      <CollapsibleTrigger aria-describedby={`backup-${backup.backupId}`} render={<Button variant="ghost" size="sm" className="group" />}>
        View manifest <ChevronDown aria-hidden="true" className="group-aria-expanded:rotate-180" />
      </CollapsibleTrigger>
    </div>
    <CollapsibleContent>
      <dl className="mt-3 space-y-2 rounded-md bg-muted/50 p-4 text-xs">
        {fields.map(([name, value]) => <div key={name} className="grid gap-1 sm:grid-cols-[10rem_minmax(0,1fr)]">
          <dt className="text-muted-foreground">{name}</dt>
          <dd className="min-w-0 font-mono">{value}</dd>
        </div>)}
      </dl>
    </CollapsibleContent>
  </Collapsible>
}

function countLabel(value: number, name: string) {
  return `${value.toLocaleString('en')} ${name}${value === 1 ? '' : 's'}`
}

const timestamps = new Intl.DateTimeFormat('en', {
  year: 'numeric', month: 'short', day: 'numeric', hour: 'numeric', minute: '2-digit', second: '2-digit', timeZoneName: 'short',
})

function Timestamp({ value }: { value: string }) {
  return <time dateTime={value} title={value}>{timestamps.format(new Date(value))}</time>
}

function postgresVersion(value: number) {
  return `${Math.trunc(value / 10000)}.${value % 10000}`
}

function backupSizeAndVersion({ postgresVersion: version, bytes }: DatabaseBackup) {
  return `PostgreSQL ${postgresVersion(version)} · ${formatBytes(bytes)}`
}

function formatBytes(bytes: number) {
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB']
  let i = 0
  while (bytes >= 1024 && i < units.length - 1) {
    bytes /= 1024
    i++
  }
  return `${bytes.toFixed(i === 0 ? 0 : 1)} ${units[i]}`
}

function OriginalRestore({ url }: { url: string }) {
  const [open, setOpen] = useState(false)
  const restore = useMutation({
    mutationFn: () => apiFetch<{ copy: string }>(url, { method: 'POST', body: '{}' }),
    retry: false,
  })
  return <>
    <Button variant="outline" disabled={restore.isPending} onClick={() => setOpen(true)}>
        {restore.isPending ? 'Restoring…' : 'Restore'}
      </Button>
    <AlertDialog open={open} onOpenChange={setOpen}>
      <AlertDialogContent><AlertDialogHeader><AlertDialogTitle>Restore to an isolated copy?</AlertDialogTitle>
        <AlertDialogDescription>Verify the original repository and create a separate PostgreSQL volume. Your live database stays unchanged.</AlertDialogDescription>
      </AlertDialogHeader><AlertDialogFooter><AlertDialogCancel>Cancel</AlertDialogCancel>
        <AlertDialogAction onClick={() => restore.mutate()}>Restore copy</AlertDialogAction>
      </AlertDialogFooter></AlertDialogContent>
    </AlertDialog>
    {restore.error && <p role="alert">{restore.error.message}</p>}
    {restore.data && <p role="status">Recovered in /var/lib/supabase-recovered/{restore.data.copy}</p>}
  </>
}
