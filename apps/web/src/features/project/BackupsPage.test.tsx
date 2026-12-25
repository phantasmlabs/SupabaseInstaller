import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { Link, MemoryRouter, Route, Routes } from 'react-router-dom'
import { setCSRFToken } from '@/api/client'
import { BackupsPage } from './BackupsPage'

const backup = {
  backupId: 'base-1', projectId: 'bee', slug: 'bee-db', revision: 3, format: 'postgres17-base-v1',
  createdAt: '2026-12-12T10:01:00Z', postgresVersion: 170006, imageId: 'sha256:' + 'a'.repeat(64),
  templateSha256: 'b'.repeat(64), systemId: '18446744073709551614', timeline: 2,
  startLsn: '0/1000000', endLsn: '0/2000000', bytes: 25 * 1024 * 1024, sha256: 'c'.repeat(64),
}
const successful = {
  operationId: backup.backupId, status: 'SUCCEEDED', createdAt: '2026-12-12T10:00:00Z',
  finishedAt: '2026-12-12T10:02:00Z', backup,
}
const assets = {
  sha256: 'd'.repeat(64), bytes: 2 * 1024 ** 2, files: 24, objects: 5, objectBytes: 1_024, functions: 1,
}
const localJob = {
  ...successful, operationId: 'point-1', scope: 'local',
  backup: { ...backup, backupId: 'point-1', scope: 'local', assets },
}
const wal = {
  backupId: 'archive-base-0', projectId: 'bee', slug: 'bee-db', state: 'archived', timeline: 3, segments: 12,
  startLsn: '0/3000000', endLsn: '0/F000000', checkedAt: '2026-12-12T12:00:00Z', lastArchivedAt: '2026-12-12T11:56:00Z',
}
const ready = { enabled: true, reason: 'ready', jobs: [] }
const coordinationReady = { ...ready, localPointEnabled: true, storageCoordinationEnabled: true }
const path = '/api/projects/bee/backups'
const json = (data: unknown, status = 200) => new Response(JSON.stringify(data), { status })
const createButton = () => screen.getByRole('button', { name: 'Create backup' })
const localButton = () => screen.getByRole('button', { name: 'Create local recovery point' })
const coordinateCheckbox = () => screen.getByRole('checkbox', { name: 'Coordinate Storage metadata writes' })
const refreshButton = () => screen.getByRole('button', { name: 'Refresh backup history' })

function mount(fetcher: typeof fetch, id = 'bee') {
  vi.stubGlobal('fetch', fetcher)
  vi.stubGlobal('PointerEvent', MouseEvent)
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } })
  return render(<QueryClientProvider client={client}>
    <MemoryRouter initialEntries={['/projects/' + id + '/backups']}>
      <Link to="/projects/other/backups">Other project</Link>
      <Routes><Route path="/projects/:projectId/backups" element={<BackupsPage />} /></Routes>
    </MemoryRouter>
  </QueryClientProvider>)
}

afterEach(() => {
  setCSRFToken('')
  vi.useRealTimers()
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
})

it.each([
  ['disabled', 'Backups are not configured'],
  ['remote', 'Read-only backup history'],
  ['not_running', 'Project database is not running'],
  ['unavailable', 'Backup service unavailable'],
])('keeps backup history readable without enabling creation for %s', async (reason, title) => {
  const fetcher = vi.fn(async () => json({ enabled: false, reason, localPointEnabled: true, jobs: [successful] }))
  mount(fetcher)
  expect(await screen.findByText(title)).toBeVisible()
  expect(createButton()).toBeDisabled()
  expect(localButton()).toBeDisabled()
  expect(screen.getByText(backup.backupId)).toBeVisible()
  if (reason === 'disabled') {
    expect(screen.getByText('--backup-root')).toBeVisible()
    expect(screen.getByText('--backup-key-file')).toBeVisible()
  }
  expect(fetcher).toHaveBeenCalledTimes(1)
})

it('hides local creation on older Managers and explains explicit lack of support without blocking a database backup', async () => {
  const user = userEvent.setup()
  const fetcher = vi.fn(async (url: RequestInfo | URL, init?: RequestInit) => {
    if (init?.method === 'POST') return json({ projectId: 'other', operationId: 'next' }, 202)
    return json(url === path ? ready : { ...ready, localPointEnabled: false })
  })
  mount(fetcher)
  await screen.findByText('No backup jobs yet')
  expect(screen.queryByRole('button', { name: 'Create local recovery point' })).not.toBeInTheDocument()
  await user.click(screen.getByRole('link', { name: 'Other project' }))
  expect(await screen.findByText(/does not support local recovery points/)).toBeVisible()
  expect(localButton()).toBeDisabled()
  expect(localButton()).toHaveAccessibleDescription(/does not support local recovery points/)
  await user.click(createButton())
  const posts = fetcher.mock.calls.filter(([, init]) => init?.method === 'POST')
  expect(posts).toHaveLength(1)
  expect(posts[0][1]?.body).toBe('{}')
})

it('requires explicit confirmation after the maintenance warning and shares admission with database backups', async () => {
  const user = userEvent.setup()
  setCSRFToken('point-csrf')
  let queued = false
  const fetcher = vi.fn(async (url: RequestInfo | URL, init?: RequestInit) => {
    if (url !== path) throw new Error(`Unexpected request ${url}`)
    if (init?.method === 'POST') {
      queued = true
      return json({ projectId: 'bee', operationId: 'point-1' }, 202)
    }
    const jobs = queued ? [{ operationId: 'point-1', scope: 'local', status: 'QUEUED', createdAt: successful.createdAt }] : []
    return json({ ...ready, localPointEnabled: true, jobs })
  })
  mount(fetcher)
  await screen.findByText('No backup jobs yet')
  await user.click(localButton())
  const dialog = within(await screen.findByRole('alertdialog', { name: 'Create a local recovery point?' }))
  expect(dialog.queryByRole('checkbox')).not.toBeInTheDocument()
  expect(dialog.getByText(/maintenance window.*Pause external writes.*in-flight object writes/i)).toBeVisible()
  expect(dialog.getByText(/Services stay online.*cause the job to fail/)).toBeVisible()
  expect(dialog.getByText(/local file-based Storage.*current and previous Edge Function releases.*runtime environment/)).toBeVisible()
  expect(dialog.getByText('db-config')).toBeVisible()
  expect(dialog.getByText(/S3 and R2 objects.*Manager data.*host TLS.*Traffic stays/)).toBeVisible()
  await user.click(dialog.getByRole('button', { name: 'Cancel' }))
  await waitFor(() => expect(screen.queryByRole('alertdialog')).not.toBeInTheDocument())
  expect(fetcher).toHaveBeenCalledTimes(1)
  await user.click(localButton())
  await user.click(await screen.findByRole('button', { name: 'Create recovery point' }))
  const row = (await screen.findByText('Queued')).closest('li')!
  expect(within(row).getByText('Local recovery point')).toBeVisible()
  expect(localButton()).toBeDisabled()
  expect(createButton()).toBeDisabled()
  const posts = fetcher.mock.calls.filter(([, init]) => init?.method === 'POST')
  expect(posts).toHaveLength(1)
  const [url, request] = posts[0]
  expect(url).toBe(path)
  expect(JSON.parse(String(request?.body))).toEqual({ scope: 'local' })
  expect(new Headers(request?.headers).get('X-CSRF-Token')).toBe('point-csrf')
})

it('only requests Storage coordination after an explicit opt-in and confirmation', async () => {
  const user = userEvent.setup()
  let queued = false
  const fetcher = vi.fn(async (_url: RequestInfo | URL, init?: RequestInit) => {
    if (init?.method === 'POST') {
      queued = true
      return json({ projectId: 'bee', operationId: 'point-1' }, 202)
    }
    const jobs = queued ? [{ operationId: 'point-1', scope: 'local', coordinateStorage: true, status: 'QUEUED', createdAt: successful.createdAt }] : []
    return json({ ...coordinationReady, jobs })
  })
  mount(fetcher)
  await screen.findByText('No backup jobs yet')
  await user.click(localButton())
  expect(coordinateCheckbox()).not.toBeChecked()
  expect(screen.getByText(/Pause external writes to Storage/)).toBeVisible()
  await user.click(coordinateCheckbox())
  expect(coordinateCheckbox()).toBeChecked()
  expect(coordinateCheckbox()).toHaveAccessibleDescription(/storage.objects and storage.buckets.*up to 5 minutes/)
  const dialog = screen.getByRole('alertdialog')
  expect(dialog).toHaveTextContent(/database capture.*sealing local files/i)
  expect(dialog).toHaveTextContent(/wait or time out.*Reads and work on other tables continue/i)
  expect(dialog).toHaveTextContent(/Storage stays online and still accepts uploads/i)
  expect(dialog).toHaveTextContent(/Pause object uploads and direct file writes.*bypass PostgreSQL/i)
  expect(dialog).toHaveTextContent(/cause the job to fail/i)
  expect(fetcher).toHaveBeenCalledTimes(1)
  await user.click(screen.getByRole('button', { name: 'Create recovery point' }))
  expect(await screen.findByText('Storage coordination requested')).toBeVisible()
  expect(localButton()).toBeDisabled()
  expect(createButton()).toBeDisabled()
  const posts = fetcher.mock.calls.filter(([, init]) => init?.method === 'POST')
  expect(posts).toHaveLength(1)
  expect(posts[0][0]).toBe(path)
  expect(JSON.parse(String(posts[0][1]?.body))).toEqual({ scope: 'local', coordinateStorage: true })
})

it('forgets a cancelled opt-in and preserves the ordinary local request', async () => {
  const user = userEvent.setup()
  const fetcher = vi.fn(async (_url: RequestInfo | URL, init?: RequestInit) => init?.method === 'POST'
    ? json({ projectId: 'bee', operationId: localJob.operationId }, 202)
    : json({ ...coordinationReady, jobs: [localJob] }))
  mount(fetcher)
  await screen.findByText('Verified')
  await user.click(localButton())
  await user.click(coordinateCheckbox())
  expect(coordinateCheckbox()).toBeChecked()
  await user.click(screen.getByRole('button', { name: 'Cancel' }))
  await waitFor(() => expect(screen.queryByRole('alertdialog')).not.toBeInTheDocument())
  await user.click(localButton())
  expect(coordinateCheckbox()).not.toBeChecked()
  await user.click(screen.getByRole('button', { name: 'Create recovery point' }))
  const posts = fetcher.mock.calls.filter(([, init]) => init?.method === 'POST')
  expect(posts).toHaveLength(1)
  expect(JSON.parse(String(posts[0][1]?.body))).toEqual({ scope: 'local' })
})

it('discards the open confirmation when the selected project changes', async () => {
  const user = userEvent.setup()
  const fetcher = vi.fn(async () => json(coordinationReady))
  mount(fetcher)
  await screen.findByText('No backup jobs yet')
  const switchProject = screen.getByRole('link', { name: 'Other project' })
  await user.click(localButton())
  await user.click(coordinateCheckbox())
  expect(coordinateCheckbox()).toBeChecked()
  fireEvent.click(switchProject)
  await waitFor(() => expect(screen.queryByRole('alertdialog')).not.toBeInTheDocument())
  await user.click(await screen.findByRole('button', { name: 'Create local recovery point' }))
  expect(coordinateCheckbox()).not.toBeChecked()
  expect(fetcher).toHaveBeenCalledTimes(2)
})

it('dismisses a checked confirmation if polling withdraws the capability without falling back to plain creation', async () => {
  const user = userEvent.setup()
  vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] })
  let available = true
  const fetcher = vi.fn(async () => json({ ...coordinationReady, wal, storageCoordinationEnabled: available }))
  mount(fetcher)
  await screen.findByText('No backup jobs yet')
  await user.click(localButton())
  await user.click(coordinateCheckbox())
  expect(coordinateCheckbox()).toBeChecked()
  available = false
  await act(async () => { await vi.advanceTimersByTimeAsync(15_000) })
  await waitFor(() => expect(screen.queryByRole('alertdialog')).not.toBeInTheDocument())
  await user.click(localButton())
  expect(screen.queryByRole('checkbox')).not.toBeInTheDocument()
  expect(screen.getByText(/Pause external writes to Storage/)).toBeVisible()
  expect(fetcher).toHaveBeenCalledTimes(2)
})

it('rechecks availability if another backup starts while the local confirmation is open', async () => {
  const user = userEvent.setup()
  vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] })
  let running = false
  const fetcher = vi.fn(async () => json({
    ...ready, wal, localPointEnabled: true,
    jobs: running ? [{ status: 'RUNNING', operationId: 'base-2', createdAt: backup.createdAt }] : [],
  }))
  mount(fetcher)
  await screen.findByText('No backup jobs yet')
  await user.click(localButton())
  const confirm = await screen.findByRole('button', { name: 'Create recovery point' })
  expect(confirm).toBeEnabled()
  running = true
  await act(async () => { await vi.advanceTimersByTimeAsync(15_000) })
  await waitFor(() => expect(confirm).toBeDisabled())
  expect(fetcher).toHaveBeenCalledTimes(2)
})

it.each(['job', 'manifest'])('distinguishes local scope from the %s and displays only public evidence', async source => {
  const user = userEvent.setup()
  const job = {
    ...localJob, scope: source === 'job' ? 'local' : undefined,
    backup: { ...localJob.backup, scope: source === 'manifest' ? 'local' : undefined,
      assets: { ...assets, names: ['private-photo.jpg'], secret: 'never-show-this-key' } },
  }
  mount(async () => json({ ...ready, localPointEnabled: true, jobs: [job, successful] }))
  const row = within((await screen.findByText(localJob.operationId)).closest('li')!)
  expect(row.getByText('Local recovery point')).toBeVisible()
  expect(row.getByText('Verified')).toBeVisible()
  expect(screen.getByText(/WAL archiving only applies to database backups/)).toBeVisible()
  expect(row.getByText('2.0 MiB asset archive · 24 files · 5 objects (1.0 KiB) · 1 function')).toBeVisible()
  await user.click(row.getByRole('button', { name: 'View manifest' }))
  expect(row.getByText('Scope').nextElementSibling).toHaveTextContent('Local recovery point')
  expect(row.getByText('Asset SHA-256').nextElementSibling).toHaveTextContent(assets.sha256)
  expect(row.getByText('Storage object bytes').nextElementSibling).toHaveTextContent('1,024')
  expect(row.getByText('Edge Functions').nextElementSibling).toHaveTextContent('1')
  expect(document.body.textContent).not.toMatch(/private-photo|never-show-this-key/)
  const database = within(screen.getByText(backup.backupId).closest('li')!)
  await user.click(database.getByRole('button', { name: 'View manifest' }))
  expect(database.getByText('Scope').nextElementSibling).toHaveTextContent('Database backup')
  expect(database.queryByText('Asset SHA-256')).not.toBeInTheDocument()
})

it('excludes local points with absent or inconsistent asset evidence from verified history', async () => {
  const broken = [
    undefined, null, {}, { ...assets, sha256: 'broken' }, { ...assets, bytes: 0 }, { ...assets, files: 0 },
    { ...assets, objects: -1 }, { ...assets, objectBytes: -1 }, { ...assets, functions: 0.5 },
    { ...assets, files: 5 }, { ...assets, objects: 0 }, { ...assets, functions: undefined },
    { ...assets, bytes: Number.MAX_SAFE_INTEGER + 1 },
  ]
  const jobs = broken.map((evidence, i) => ({
    ...localJob, operationId: `broken-${i}`, backup: { ...localJob.backup, backupId: `broken-${i}`, assets: evidence },
  }))
  mount(async () => json({ ...ready, localPointEnabled: true, jobs }))
  expect(await screen.findByText('None in recent history')).toBeVisible()
  expect(screen.getAllByText('Local assets unverified')).toHaveLength(broken.length)
  expect(screen.queryByText('Verified')).not.toBeInTheDocument()
  expect(screen.queryByRole('button', { name: 'View manifest' })).not.toBeInTheDocument()
})

it('accepts valid local assets without objects or user functions', async () => {
  const evidence = { ...assets, files: 2, objects: 0, objectBytes: 0, functions: 0 }
  const job = { ...localJob, backup: { ...localJob.backup, assets: evidence } }
  mount(async () => json({ ...ready, jobs: [job] }))
  expect(await screen.findByText('Verified')).toBeVisible()
  expect(screen.getByText(/2 files · 0 objects \(0 B\) · 0 functions/)).toBeVisible()
})

it.each([1, 300_000])('displays verified Storage lock evidence of %i milliseconds even when creation is no longer enabled', async storageLockMs => {
  const user = userEvent.setup()
  const job = { ...localJob, coordinateStorage: true, backup: { ...localJob.backup, coordinateStorage: true, storageLockMs } }
  mount(async () => json({ ...ready, jobs: [job] }))
  expect(await screen.findByText('Verified')).toBeVisible()
  await user.click(screen.getByRole('button', { name: 'View manifest' }))
  expect(screen.getByText('Storage coordination').nextElementSibling).toHaveTextContent('Metadata writes blocked')
  expect(screen.getByText('Storage lock duration').nextElementSibling).toHaveTextContent(`${storageLockMs.toLocaleString('en')} ms`)
})

it('excludes missing, out-of-bounds and inconsistent Storage lock evidence from verified history', async () => {
  const badEvidence = [
    ...[undefined, null, 0, -1, 1.5, 300_001, '250'].map(storageLockMs => ({ coordinateStorage: true, storageLockMs })),
    { coordinateStorage: undefined, storageLockMs: 500 },
    { coordinateStorage: true, storageLockMs: 500, jobFlag: false },
    { coordinateStorage: undefined, storageLockMs: 500, jobFlag: false },
  ]
  const jobs = badEvidence.map((evidence, i) => ({
    ...localJob, operationId: `broken-${i}`, coordinateStorage: 'jobFlag' in evidence ? evidence.jobFlag : true,
    backup: { ...localJob.backup, backupId: `broken-${i}`, coordinateStorage: evidence.coordinateStorage, storageLockMs: evidence.storageLockMs },
  }))
  mount(async () => json({ ...ready, jobs }))
  expect(await screen.findByText('None in recent history')).toBeVisible()
  expect(screen.getAllByText('Storage coordination unverified')).toHaveLength(jobs.length)
  expect(screen.queryByText('Verified')).not.toBeInTheDocument()
  expect(screen.queryByRole('button', { name: 'View manifest' })).not.toBeInTheDocument()
})

it('shows the last verified record across newer failures and exposes the exact manifest and copy action', async () => {
  const user = userEvent.setup()
  const write = vi.spyOn(navigator.clipboard, 'writeText').mockResolvedValue()
  const failed = { operationId: 'failed-3', status: 'FAILED', createdAt: '2026-12-13T01:00:00Z', failure: 'Repository is full' }
  const incomplete = { operationId: 'missing-2', status: 'SUCCEEDED', createdAt: '2026-12-12T23:00:00Z' }
  mount(async () => json({ ...ready, jobs: [failed, incomplete, successful] }))
  expect(await screen.findByText('Repository is full')).toBeVisible()
  expect(screen.getByText('Manifest unavailable')).toBeVisible()
  const latest = screen.getByRole('heading', { name: 'Last verified backup' }).closest('section')!
  expect(within(latest).getByText('PostgreSQL 17.6 · 25.0 MiB')).toBeVisible()
  expect(latest.querySelector('time')).toHaveAttribute('datetime', successful.finishedAt)
  expect(screen.getByText('Encrypted')).toBeVisible()
  expect(screen.getByText('Manual retention')).toBeVisible()
  expect(screen.getByText('db-config')).toBeVisible()
  expect(screen.getByText(/WAL required for this base backup/)).toBeVisible()
  expect(screen.getByText(/Storage objects and Edge Functions are excluded.*restore drill/)).toBeVisible()
  expect(screen.getByText(/administrator can manually enable WAL archiving/)).toBeVisible()
  expect(screen.queryByText(/PITR.*unavailable/)).not.toBeInTheDocument()
  expect(screen.queryByRole('button', { name: /restore|delete|install|retry/i })).not.toBeInTheDocument()
  await user.click(screen.getByRole('button', { name: 'Copy Backup ID' }))
  expect(write).toHaveBeenCalledWith(backup.backupId)
  const manifest = screen.getByRole('button', { name: 'View manifest' })
  expect(manifest).toHaveAttribute('aria-expanded', 'false')
  await user.click(manifest)
  expect(manifest).toHaveAttribute('aria-expanded', 'true')
  for (const value of [backup.slug, backup.format, '17.6', '26,214,400', backup.systemId, backup.startLsn, backup.endLsn, backup.imageId, backup.templateSha256, backup.sha256]) {
    expect(screen.getByText(value)).toBeVisible()
  }
})

it('shows recorded WAL boundaries for the selected base backup without claiming a recovery window or enabling writes', async () => {
  mount(async () => json({ ...ready, jobs: [successful], wal }))
  const archive = within(await screen.findByRole('region', { name: 'WAL archive' }))
  expect(archive.getByText('Archived')).toBeVisible()
  expect(archive.getByText(wal.backupId)).toBeVisible()
  expect(archive.queryByText(backup.backupId)).not.toBeInTheDocument()
  expect(archive.getByText('Timeline').nextElementSibling).toHaveTextContent('3')
  expect(archive.getByText('Archived segments').nextElementSibling).toHaveTextContent('12')
  expect(archive.getByText('Start LSN').nextElementSibling).toHaveTextContent(wal.startLsn)
  expect(archive.getByText('End LSN (exclusive)').nextElementSibling).toHaveTextContent(wal.endLsn)
  expect(archive.getByTitle(wal.checkedAt)).toHaveAttribute('datetime', wal.checkedAt)
  expect(archive.getByTitle(wal.lastArchivedAt)).toHaveAttribute('datetime', wal.lastArchivedAt)
  expect(archive.getByText(/LSN.*cannot establish.*point-in-time recovery/)).toBeVisible()
  expect(archive.queryByRole('button')).not.toBeInTheDocument()
  expect(archive.queryByText(/replication slot|protected|RPO/i)).not.toBeInTheDocument()
  expect(screen.queryByText(/manually enable WAL/)).not.toBeInTheDocument()
})

it('shows optional physical slot retention separately from archived WAL and disk capacity', async () => {
  const retention = { state: 'reserved', limitBytes: 2 * 1024 ** 3, safeBytes: 512 * 1024 ** 2, restartLsn: '0/5000000' }
  mount(async () => json({ ...ready, wal: { ...wal, retention } }))
  const slot = within(await screen.findByRole('region', { name: 'Physical replication slot' }))
  expect(slot.getByRole('status')).toHaveTextContent('Reserved')
  expect(slot.getByText('Retention limit').nextElementSibling).toHaveTextContent('2.0 GiB')
  expect(slot.getByText('Estimated WAL headroom').nextElementSibling).toHaveTextContent('512.0 MiB')
  expect(slot.getByText('Restart LSN').nextElementSibling).toHaveTextContent(retention.restartLsn)
  expect(slot.getByText(/PostgreSQL estimates.*WAL.*disk space/i)).toBeVisible()
  expect(slot.queryByRole('button')).not.toBeInTheDocument()
  expect(slot.queryByRole('link')).not.toBeInTheDocument()
  expect(screen.getByText('Archived')).toBeVisible()
  expect(createButton()).toBeEnabled()
})

it('keeps zero retention values distinct from absent measurements when the slot is at risk', async () => {
  const retention = { state: 'at_risk', limitBytes: 0, safeBytes: 0 }
  mount(async () => json({ ...ready, wal: { ...wal, retention } }))
  const slot = within(await screen.findByRole('region', { name: 'Physical replication slot' }))
  expect(slot.getByRole('status')).toHaveTextContent('At risk')
  expect(slot.getByText(/little headroom.*retention/i)).toBeVisible()
  expect(slot.getByText('Retention limit').nextElementSibling).toHaveTextContent('0 B')
  expect(slot.getByText('Estimated WAL headroom').nextElementSibling).toHaveTextContent('0 B')
  expect(slot.getByText('Restart LSN').nextElementSibling).toHaveTextContent('Not reported')
})

it.each([
  ['lost', 'Lost', /collection alone cannot confirm/i],
  ['unavailable', 'Unavailable', /cannot confirm retention.*finite limit/i],
] as const)('shows %s slot status alongside archive warnings without inventing measurements', async (state, label, warning) => {
  mount(async () => json({ ...ready, wal: { ...wal, state: 'gap', retention: { state } } }))
  const slot = within(await screen.findByRole('region', { name: 'Physical replication slot' }))
  expect(slot.getByRole('status')).toHaveTextContent(label)
  expect(slot.getByText(warning)).toBeVisible()
  expect(slot.getAllByText('Not reported')).toHaveLength(3)
  expect(screen.getByText(/check for missing WAL segments and create a new base backup/i)).toBeVisible()
  expect(screen.getByText(/LSN.*cannot establish.*point-in-time recovery/)).toBeVisible()
})

it.each([
  ['reserved', 'Reserved', /retained the WAL/i],
  ['lost', 'Lost', /collection alone cannot confirm/i],
] as const)('marks a stale %s slot and keeps its last recorded status', async (state, label, detail) => {
  const retention = { state, safeBytes: state === 'reserved' ? 1024 : undefined }
  mount(async () => json({ ...ready, wal: { ...wal, state: 'stale', retention } }))
  const slot = within(await screen.findByRole('region', { name: 'Physical replication slot' }))
  expect(slot.getByRole('status')).toHaveTextContent(`Last reported · ${label}`)
  expect(slot.getByText(/current retention is unknown/i)).toBeVisible()
  expect(slot.getByText(detail)).toBeVisible()
  expect(slot.getByText('Estimated WAL headroom').nextElementSibling).toHaveTextContent(state === 'reserved' ? '1.0 KiB' : 'Not reported')
  expect(screen.getByText(/archive check timed out/i)).toBeVisible()
})

it.each([
  ['waiting', 'Waiting', /first completed WAL segment/],
  ['lagging', 'Lagging', /completed WAL segments are pending/i],
  ['gap', 'Gap', /check for missing WAL segments and create a new base backup/i],
  ['unavailable', 'Unavailable', /check the local WAL collector/i],
  ['stale', 'Stale', /archive check timed out/i],
] as const)('explains a %s WAL archive and keeps the base backup action independent', async (state, badge, detail) => {
  mount(async () => json({ ...ready, wal: { ...wal, state, segments: 0, endLsn: undefined, lastArchivedAt: undefined } }))
  const archive = within(await screen.findByRole('region', { name: 'WAL archive' }))
  expect(archive.getByText(badge)).toBeVisible()
  expect(archive.getByText(detail)).toBeVisible()
  expect(archive.getByText('End LSN (exclusive)').nextElementSibling).toHaveTextContent('Not recorded')
  expect(archive.getByText('Last archived').nextElementSibling).toHaveTextContent('Not recorded')
  expect(createButton()).toBeEnabled()
})

it('keeps history and manual backups available when the WAL status lookup alone failed', async () => {
  const user = userEvent.setup()
  const fetcher = vi.fn(async (_url: RequestInfo | URL, init?: RequestInit) => init?.method === 'POST'
    ? json({ operationId: 'next', projectId: 'bee' }, 202)
    : json({ ...ready, jobs: [successful], walUnavailable: true }))
  mount(fetcher)
  expect(await screen.findByText('WAL archive status unavailable')).toBeVisible()
  expect(screen.queryByText(/manually enable WAL/)).not.toBeInTheDocument()
  expect(screen.getByText(backup.backupId)).toBeVisible()
  await user.click(createButton())
  expect(await screen.findByText(/Request accepted/)).toBeVisible()
  expect(fetcher.mock.calls.filter(([, init]) => init?.method === 'POST')).toHaveLength(1)
})

it('polls WAL every 15 seconds, prioritizes a running backup, and stops when both are absent', async () => {
  vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] })
  const running = { operationId: 'next', status: 'RUNNING', createdAt: successful.createdAt }
  const responses = [
    { ...ready, wal },
    { ...ready, wal, jobs: [running] },
    { ...ready, wal: { ...wal, state: 'lagging' }, jobs: [successful] },
    { ...ready, walUnavailable: true },
    ready,
  ]
  const fetcher = vi.fn(async () => json(responses.shift() ?? ready))
  mount(fetcher)
  await screen.findByText('Archived')
  const tick = async (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })
  await tick(14_999)
  expect(fetcher).toHaveBeenCalledTimes(1)
  await tick(1)
  expect(await screen.findByText('Running')).toBeVisible()
  await tick(2_000)
  expect(await screen.findByText('Lagging')).toBeVisible()
  await tick(14_999)
  expect(fetcher).toHaveBeenCalledTimes(3)
  await tick(1)
  expect(await screen.findByText('WAL archive status unavailable')).toBeVisible()
  await tick(15_000)
  expect(await screen.findByText(/administrator can manually enable WAL archiving/)).toBeVisible()
  await tick(30_000)
  expect(fetcher).toHaveBeenCalledTimes(5)
})

it('submits once with CSRF, refreshes immediately, and polls from acceptance through queued, running and verified', async () => {
  const user = userEvent.setup()
  setCSRFToken('test-csrf')
  vi.useFakeTimers({ toFake: ['setInterval', 'clearInterval'] })
  const states = [[], [], ['QUEUED'], ['RUNNING'], ['SUCCEEDED']]
  const fetcher = vi.fn(async (url: RequestInfo | URL, init?: RequestInit) => {
    if (url !== path) throw new Error(`Unexpected request ${url}`)
    if (init?.method === 'POST') return json({ projectId: 'bee', operationId: successful.operationId }, 202)
    const jobs = states.shift()?.map(status => status === 'SUCCEEDED' ? successful : {
      status, operationId: successful.operationId, createdAt: successful.createdAt,
    }) ?? []
    return json({ ...ready, jobs })
  })
  mount(fetcher)
  expect(await screen.findByText('No backup jobs yet')).toBeVisible()
  expect(createButton()).toBeEnabled()
  await user.click(createButton())
  expect(await screen.findByText(/Request accepted/)).toBeVisible()
  expect(fetcher).toHaveBeenCalledTimes(3)
  const [, request] = fetcher.mock.calls[1]
  expect(request).toMatchObject({ method: 'POST', body: '{}', credentials: 'include' })
  expect(new Headers(request?.headers).get('X-CSRF-Token')).toBe('test-csrf')
  for (const label of ['Queued', 'Running', 'Verified']) {
    expect(createButton()).toBeDisabled()
    await act(async () => { await vi.advanceTimersByTimeAsync(2_000) })
    expect(await screen.findByText(label)).toBeVisible()
  }
  expect(createButton()).toBeEnabled()
  await act(async () => { await vi.advanceTimersByTimeAsync(10_000) })
  expect(fetcher).toHaveBeenCalledTimes(6)
  expect(fetcher.mock.calls.filter(([, init]) => init?.method === 'POST')).toHaveLength(1)
  // The completed operation may eventually drop out of the history window.
  await user.click(refreshButton())
  expect(await screen.findByText('No backup jobs yet')).toBeVisible()
  expect(createButton()).toBeEnabled()
})

it('prevents duplicate requests on a conflict and clears job and error state when switching projects', async () => {
  const user = userEvent.setup()
  let admitted = false
  mount(async (url, init) => {
    if (url === '/api/projects/other/backups') return json(ready)
    if (init?.method === 'POST') {
      admitted = true
      return json({ error: { code: 'BACKUP_BUSY', message: 'Another backup is active' } }, 409)
    }
    return json({ ...ready, jobs: admitted ? [{ operationId: 'busy-job', status: 'RUNNING', createdAt: successful.createdAt }] : [] })
  })
  await screen.findByText('No backup jobs yet')
  await user.click(createButton())
  expect(await screen.findByText('Another backup is active')).toBeVisible()
  expect(screen.getByText('Running')).toBeVisible()
  expect(createButton()).toBeDisabled()
  await user.click(screen.getByRole('link', { name: 'Other project' }))
  expect(await screen.findByText('No backup jobs yet')).toBeVisible()
  expect(createButton()).toBeEnabled()
  expect(screen.queryByText('Another backup is active')).not.toBeInTheDocument()
  expect(screen.queryByText('busy-job')).not.toBeInTheDocument()
})

it('distinguishes a failed load from an empty history and disables writes after a failed refresh', async () => {
  const user = userEvent.setup()
  let online = false
  mount(async () => {
    if (!online) throw new TypeError('Manager offline')
    return json({ ...ready, jobs: [successful] })
  })
  expect(await screen.findByText('Could not load backup history')).toBeVisible()
  expect(screen.queryByText('No backup jobs yet')).not.toBeInTheDocument()
  expect(createButton()).toBeDisabled()
  online = true
  await user.click(screen.getByRole('button', { name: 'Retry' }))
  expect(await screen.findByText(backup.backupId)).toBeVisible()
  await waitFor(() => expect(createButton()).toBeEnabled())
  online = false
  await user.click(refreshButton())
  expect(await screen.findByText('Could not refresh backup history')).toBeVisible()
  expect(screen.getByText(backup.backupId)).toBeVisible()
  expect(createButton()).toBeDisabled()
})

it('confirms joint actions and restores only the verified point using its opaque ID', async () => {
  const user = userEvent.setup()
  setCSRFToken('joint-csrf')
  const point = 'b'.repeat(32)
  const job = { operationId: point, scope: 'joint', point, verified: true, status: 'SUCCEEDED',
    createdAt: backup.createdAt, target: backup.createdAt, objects: 2 }
  const jobs = [job, { ...job, point: 'c'.repeat(32), operationId: 'c'.repeat(32), verified: false },
    { operationId: 'legacy', backupId: 'set-ffffffffffffffff', status: 'SUCCEEDED', verified: true, createdAt: backup.createdAt }]
  const requests: unknown[] = []
  const id = 'ha.k3s-' + 'a'.repeat(32)
  const fetcher = vi.fn(async (url: RequestInfo | URL, init?: RequestInit) => {
    expect(url).toBe('/api/projects/' + id + '/backups')
    if (init?.method === 'POST') {
      requests.push(JSON.parse(init.body as string))
      return json({ projectId: id, operationId: point }, 202)
    }
    return json({ ...ready, jointEnabled: true, jointRestoreEnabled: true, jobs })
  })
  mount(fetcher, id)
  await user.click(await screen.findByRole('button', { name: 'Create joint recovery point' }))
  expect(await screen.findByText(/Writes resume automatically/)).toBeVisible()
  expect(requests).toEqual([])
  await user.click(screen.getByRole('button', { name: 'Create recovery point' }))
  await waitFor(() => expect(requests).toEqual([{ scope: 'joint' }]))
  const restore = screen.getByRole('button', { name: 'Restore isolated copy' })
  await waitFor(() => expect(restore).toBeEnabled())
  await user.click(restore)
  expect(await screen.findByText(/The database stays read-only/)).toBeVisible()
  await user.click(screen.getByRole('button', { name: 'Start isolated restore' }))
  await waitFor(() => expect(requests[1]).toEqual({ scope: 'jointRestore', point }))
})
