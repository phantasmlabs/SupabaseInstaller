import { FunctionToken } from './FunctionToken'
import { useQuery } from '@tanstack/react-query'
import { useId, useState } from 'react'
import { APIError, apiFetch } from '@/api/client'
import {
  AlertDialog, AlertDialogAction, AlertDialogCancel, AlertDialogContent, AlertDialogDescription,
  AlertDialogFooter, AlertDialogHeader, AlertDialogTitle,
} from '@/components/ui/alert-dialog'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { matchesSnapshot, useApps, useGateways } from './useWriters'

type Version = { operationId?: string; serverId: string; name: string; sha256: string; active: boolean; createdAt: string }
const recoverySteps = {
  switching: 'Wait for the database switch to finish.',
  'check-gateway': 'Resolve the pending gateway operation before continuing.',
  'start-app': 'Start the missing app after confirming this seat is still required.',
  'check-app': 'Check the pending app operation and version before continuing.',
  drain: 'Move upstream traffic away, then stop the local gateway.',
  'restart-app': 'Restart the app after confirming traffic has drained.',
  'restore-gateway': 'Check the app, then restore its local gateway.',
  verify: 'Verify live requests before restoring traffic.',
}
type Batch = { rollbackFrom?: string; edgeCount?: number; managed?: boolean; name: string; target: string; seats: { seat: string; gateway: string }[] }
type Checkpoint = { drainedId?: string; seat: string; name: string; target: string; previous: string; step: keyof typeof recoverySteps }
type Selection = { rollout?: boolean; name: string; sha256: string; expected: string }
type Change = Selection | { remove: Version }
type Props = { serverId: string; disabled: boolean }
const hint = 'text-[13px] leading-5 text-muted-foreground'
const validName = (name: string) => typeof name === 'string' && /^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$/.test(name) &&
  name !== 'main' && name !== 'health'
const limit = 16 * 1024

function readVersions(rows: Version[], serverId: string) {
  const active = new Set<string>()
  const ids = new Set<string>()
  if (!Array.isArray(rows) || rows.length > 64) throw new Error('Invalid function history')
  return rows.map(row => {
    const { name, sha256, createdAt, operationId } = row
    if (operationId !== undefined && (typeof operationId !== 'string' || !/^[a-f0-9]{32}$/.test(operationId))) throw new Error('Invalid upload operation')
    if (row.serverId !== serverId || !validName(name) || typeof sha256 !== 'string' || !/^[0-9a-f]{64}$/.test(sha256) ||
      typeof createdAt !== 'string' || !Number.isFinite(Date.parse(createdAt)) || typeof row.active !== 'boolean' ||
      ids.has(name + sha256) || (row.active && (active.has(name) || active.size >= 8))) throw new Error('Invalid version')
    ids.add(name + sha256)
    if (row.active) active.add(name)
    return { serverId, name, sha256, createdAt, operationId, active: row.active }
  }).sort((a, b) => a.name.localeCompare(b.name) || Date.parse(b.createdAt) - Date.parse(a.createdAt))
}

function readSource(file: File): Promise<string> {
  return new Promise((resolve, reject) => {
    const reader = new FileReader()
    reader.onerror = reader.onabort = () => reject(new Error('Cannot read file'))
    reader.onload = () => {
      try {
        const source = new TextDecoder('utf-8', { fatal: true, ignoreBOM: true }).decode(reader.result as ArrayBuffer)
        if (!source.trim() || source.includes('\0')) throw new Error()
        resolve(source)
      } catch { reject(new APIError(400, 'HA_FUNCTION_INVALID', 'Invalid source')) }
    }
    reader.readAsArrayBuffer(file)
  })
}

export function FunctionVersions(props: Props & { defaultOpen?: boolean }) {
  const [open, setOpen] = useState(props.defaultOpen ?? false)
  const [saving, setSaving] = useState(false)
  return <section className="min-w-0 space-y-3 border-t pt-3" aria-label="Private Edge Functions">
    <div className="flex flex-wrap items-center justify-between gap-2">
      <h5 className="font-medium">Private Edge Functions</h5>
      <Button size="sm" variant="outline" aria-expanded={open} disabled={saving || props.disabled}
        onClick={() => setOpen(!open)}>{open ? 'Hide versions' : 'Manage versions'}</Button>
    </div>
    {open && <Versions {...props} saving={saving} setSaving={setSaving} />}
  </section>
}

function Versions({ serverId, disabled, saving, setSaving }: Props & { saving: boolean; setSaving: (value: boolean) => void }) {
  const id = useId()
  const path = '/api/ha/servers/' + encodeURIComponent(serverId) + '/functions'
  const [name, setName] = useState('')
  const [files, setFiles] = useState<File[]>([])
  const [inputKey, setInputKey] = useState(0)
  const [review, setReview] = useState(false)
  const [selection, setSelection] = useState<Change>()
  const [notice, setNotice] = useState<{ error: boolean; text: string }>()
  const { list: apps } = useApps(true)
  const { list: gateways } = useGateways(review)
  const [batch, setBatch] = useState<Batch>()
  const [drain, setDrain] = useState<{ checkpoint: Checkpoint; gateway: string }>()
  const versions = useQuery({
    queryKey: ['ha-preflight', 'function-versions', serverId], gcTime: 0, retry: false,
    queryFn: async ({ signal }) => {
      const data = await apiFetch<{ versions: Version[] }>(path, { signal })
      return readVersions(data.versions, serverId)
    },
  })
  const rows = versions.data ?? []
  const active = rows.filter(v => v.active)
  const current = (fn: string) => active.find(v => v.name === fn)?.sha256 ?? ''
  const busy = disabled || saving || versions.isFetching
  const locked = !apps.isSuccess || apps.isFetching || !apps.data || apps.data.some(a => a.serverId === serverId)
  const size = files.reduce((sum, f) => sum + f.size + (files.length > 1 ? f.name.length + 2 : 0), files.length > 1 ? 5 : 0)
  const invalidFile = files.length > 0 && (files.length > 16 || size > limit || !files.some(f => f.name === 'index.ts') ||
    files.some(f => !f.size || !/^[A-Za-z0-9_][A-Za-z0-9_-]{0,62}\.ts$/.test(f.name)) ||
    new Set(files.map(f => f.name)).size !== files.length)
  const canStage = !busy && versions.isSuccess && rows.length < 64 && validName(name) && files.length > 0 && !invalidFile
  const canChange = !busy && versions.isSuccess && !locked
  const running = apps.data?.filter(a => a.serverId === serverId) ?? []
  const seats = useQuery({
    queryKey: ['ha-preflight', 'function-seats', serverId, running.map(a => a.id + a.state).join()],
    enabled: review && apps.isSuccess, retry: false, gcTime: 0,
    queryFn: async ({ signal }) => {
      type Seat = { appId: string; seat: string; state: string; releases: { name: string; sha256: string }[] }
      const result = await apiFetch<{ seats: Seat[]; rollout?: Checkpoint[]; managedEdge?: boolean; edgeCount?: number }>(path + '/seats', { signal })
      if (!Array.isArray(result.seats) || result.seats.length !== running.length) throw new Error()
      const progress = result.rollout ?? []
      if (!Array.isArray(progress) || progress.length > 3 || new Set(progress.map(p => p.seat)).size !== progress.length ||
        progress.some(p => (p.drainedId !== undefined && (typeof p.drainedId !== 'string' || !/^[a-f0-9]{32}$/.test(p.drainedId))) ||
          p.name !== progress[0].name || p.target !== progress[0].target || p.previous !== progress[0].previous ||
          !['A', 'B', 'C'].includes(p.seat) || !validName(p.name) ||
          typeof p.target !== 'string' || typeof p.previous !== 'string' || !/^[a-f0-9]{64}$/.test(p.target) ||
          !/^[a-f0-9]{64}$/.test(p.previous) || p.previous === p.target || typeof p.step !== 'string' ||
          !Object.prototype.hasOwnProperty.call(recoverySteps, p.step))) throw new Error()
      const assignments = running.map(a => {
        const row = result.seats.find(r => r.appId === a.id && r.seat === a.seat && r.state === a.state)
        if (!row || row.releases.length > 8 || new Set(row.releases.map(v => v.name)).size !== row.releases.length) throw new Error()
        return { seat: a.seat, releases: row.releases.map(({ name, sha256 }) => {
          if (!validName(name) || !/^[a-f0-9]{64}$/.test(sha256)) throw new Error()
          return { name, sha256 }
        }) }
      })
      for (const p of progress) {
        const app = assignments.find(a => a.seat === p.seat)
        const pinned = app?.releases.find(r => r.name === p.name)?.sha256
        if ((p.step === 'start-app' && app) ||
          (['verify', 'restore-gateway'].includes(p.step) && pinned !== p.target) ||
          (['restart-app', 'drain'].includes(p.step) && (!pinned || pinned === p.target))) throw new Error()
      }
      const edgeCount = result.edgeCount ?? 1
      return { progress, assignments, edgeCount, managed: result.managedEdge === true && [1, 2].includes(edgeCount) }
    },
  })
  const canRoll = !busy && !apps.isFetching && apps.isSuccess && review && seats.isSuccess && !seats.isFetching &&
    seats.data.progress.every(p => current(p.name) === p.target) && running.length > 0 && running.every(a => a.state === 'running' && a.requireJwt)
  const refresh = () => Promise.all([apps.refetch(), versions.refetch(), ...(review ? [seats.refetch()] : [])])

  function rolloutCandidate(p: Checkpoint) {
    if (!canRoll || !gateways.isSuccess || gateways.isFetching ||
      !seats.data?.progress.includes(p)) return
    const routes = gateways.data?.filter(g => g.serverId === serverId && g.localOnly &&
      g.state === 'running' && matchesSnapshot(g, running)) ?? []
    if (p.drainedId && ['restart-app', 'start-app', 'restore-gateway'].includes(p.step) &&
      routes.some(g => g.seat !== p.seat) && !gateways.data?.some(g => g.serverId === serverId && g.seat === p.seat)) return p.drainedId
    if (p.step === 'drain' && !p.drainedId && routes.length >= 2) return routes.find(g => g.seat === p.seat)?.id
  }

  function batchCandidate(managed = false): Batch | undefined {
    if (!canRoll || !gateways.isSuccess || gateways.isFetching || !gateways.data || !seats.data) return
    const progress = seats.data.progress
    if (progress.length < 2 || (managed ? !seats.data.managed : !progress.some(p => p.step !== 'verify'))) return
    const routes = gateways.data.filter(g => g.serverId === serverId)
    if (!routes.length || routes.some(g => !g.localOnly || g.state !== 'running' || !matchesSnapshot(g, running))) return
    const members: Batch['seats'] = []
    let missing = 0
    for (const p of progress) {
      const live = routes.find(g => g.seat === p.seat)
      if (live && !p.drainedId && (p.step === 'verify' || p.step === 'drain')) {
        members.push({ seat: p.seat, gateway: live.id })
      } else if (!live && p.drainedId && ['restart-app', 'start-app', 'restore-gateway'].includes(p.step)) {
        missing++
        members.push({ seat: p.seat, gateway: p.drainedId })
      } else return
    }
    if (missing > 1 || routes.length + missing !== members.length) return
    return { ...(managed ? { managed: true, edgeCount: seats.data.edgeCount } : {}), name: progress[0].name, target: progress[0].target, seats: members.sort((a, b) => a.seat.localeCompare(b.seat)) }
  }
  const candidate = batchCandidate()
  const online = batchCandidate(true)
  const prior = seats.data?.progress[0]?.previous
  const rollback = online && prior && rows.some(v => v.name === online.name && !v.active && v.sha256 === prior)
    ? { ...online, target: prior, rollbackFrom: online.target } : undefined
  const reviewed = batch && JSON.stringify(batch) === JSON.stringify(batch.rollbackFrom ? rollback : batch.managed ? online : candidate)

  async function runBatch() {
    if (!reviewed || !batch) return
    setBatch(undefined)
    setSaving(true)
    setNotice({ error: false, text: batch.managed ? 'Checking capacity and updating one seat at a time.' : 'Updating seats one at a time. Keep upstream traffic isolated.' })
    try {
      const { rollbackFrom, ...plan } = batch
      const body = { ...plan, isolated: !batch.managed }
      const result = await apiFetch<unknown>(path + (rollbackFrom ? '/rollback-batch' : '/rollout-batch'), {
        method: 'POST', body: JSON.stringify(rollbackFrom ? { expected: rollbackFrom, batch: body } : body),
      })
      if (result !== undefined) throw new Error()
      setNotice({ error: false, text: batch.managed ? 'All managed gateways verified and routing restored.' : 'All gateways verified. Test live requests before restoring upstream traffic.' })
    } catch (error) {
      setNotice({ error: true, text: batch.rollbackFrom ?
        'Rollback not confirmed. Check the selected target and seat versions. If the previous version is selected, resume the managed rollout.' : batch.managed ? (error instanceof APIError && error.code === 'HA_ROLLOUT_CAPACITY' ?
        'Remaining replicas would fall below the deployment minimum. Check gateway, PostgREST and Functions capacity.' :
        'Managed rollout not confirmed. A seat may remain isolated. Refresh and review the managed rollout before retrying.') : 'Batch incomplete or unconfirmed. Keep upstream traffic isolated and refresh seat versions before retrying.' })
    } finally {
      await Promise.all([refresh(), gateways.refetch()])
      setSaving(false)
    }
  }

  async function applySeatAction() {
    if (!drain || rolloutCandidate(drain.checkpoint) !== drain.gateway) return
    const { gateway, checkpoint: p } = drain
    setDrain(undefined)
    setSaving(true)
    setNotice(undefined)
    try {
      const result = await apiFetch<unknown>(path + (p.drainedId ? '/resume/' : '/drain/') + gateway + '/' + p.name + '/' + p.target, { method: 'POST' })
      if (result !== undefined) throw new Error()
      setNotice({ error: false, text: p.drainedId ? 'App and gateway verified on ' + p.seat + '. Test live requests before routing traffic back.' : 'Gateway stopped on ' + p.seat + '. Check the seat before restarting its app.' })
    } catch {
      setNotice({ error: true, text: p.drainedId ? 'Recovery not confirmed. Keep traffic off this seat and refresh its status.' : 'Drain not confirmed. Check the other routes and refresh gateway status before continuing.' })
    } finally {
      await Promise.all([refresh(), gateways.refetch()])
      setSaving(false)
    }
  }

  const canRemove = (v: Version) => !busy && versions.isSuccess &&
    !seats.data?.progress.some(p => p.name === v.name && p.previous === v.sha256 && (running.length || p.drainedId)) && !seats.data?.assignments.some(s => s.releases.some(r => r.name === v.name && r.sha256 === v.sha256)) &&
    rows.some(row => !row.active && row.name === v.name && row.sha256 === v.sha256 && row.createdAt === v.createdAt)
  const removing = selection && 'remove' in selection ? selection.remove : undefined

  async function save(change?: Change) {
    const deletion = change && 'remove' in change ? change.remove : undefined
    if (change) {
      if ('remove' in change ? !canRemove(change.remove) : !(change.rollout ? canRoll : canChange) || change.expected !== current(change.name)) return
    } else if (!canStage || !files.length) return
    setSelection(undefined)
    setSaving(true)
    setNotice(undefined)
    try {
      // Keep source out of the query and mutation caches.
      const response = deletion
        ? await apiFetch<unknown>(path + '/' + deletion.name + '/' + deletion.sha256, { method: 'DELETE' })
        : await apiFetch<unknown>(path + (change && 'rollout' in change && change.rollout ? '/rollout' : change ? '/select' : ''), {
          method: 'POST', headers: change ? undefined : { Prefer: 'return=representation' },
          body: JSON.stringify(change && 'expected' in change ? { name: change.name, sha256: change.sha256, expected: change.expected } : (files.length === 1 ? { name, source: await readSource(files[0]) } :
            { name, files: Object.fromEntries(await Promise.all(files.map(async f => [f.name, await readSource(f)]))) })),
        })
      if (response !== undefined) {
        const receipt = readVersions([response as Version], serverId)[0]
        if (change || receipt.name !== name || !receipt.operationId) throw new Error('Invalid receipt')
      }
      if (!change) {
        setFiles([])
        setInputKey(key => key + 1)
      }
      setNotice({ error: false, text: deletion ? 'Version removed from Manager. Node files are unchanged.' : change ? 'Selection saved for the next app startup.' : 'Version uploaded. Select it to use it at the next app startup.' })
    } catch (error) {
      const code = error instanceof APIError ? error.code : ''
      setNotice({ error: true, text: code === 'HA_FUNCTION_INVALID' ? 'Check the function name and UTF-8 source file.' :
        code === 'HA_FUNCTION_CONFLICT' ? 'The selection or app state changed. Check the latest versions before retrying.' :
          'Could not confirm this change. Check the latest versions before retrying.' })
    } finally {
      await refresh()
      setSaving(false)
    }
  }

  return <div className="min-w-0 space-y-3">
    <p className={hint}>Use only trusted code. New deployments require a valid project HS256 JWT as a Bearer token.
      To enable this check for existing deployments, stop all gateways and apps, then restart the apps and gateways.
      Select index.ts and up to 15 sibling UTF-8 .ts modules together. The version limit is 16 KiB including module names and separators. Keep credentials out of source files.</p>
    <Button variant="ghost" size="sm" disabled={busy} onClick={() => { setNotice(undefined); void refresh() }}>Refresh versions</Button>
    {versions.isSuccess && active.length > 0 && <FunctionToken serverId={serverId} />}
    {versions.isPending ? <p role="status" className={hint}>Checking versions…</p> : versions.isError ?
      <p role="alert">{versions.error instanceof APIError && [404, 405].includes(versions.error.status) ?
        'Function versions are unavailable on this Manager.' : 'Cannot confirm function versions. Refresh versions to retry.'}</p> : <>
      <div className="grid min-w-0 items-end gap-2 md:grid-cols-[1fr_1fr_auto]">
        <div className="min-w-0 space-y-1"><Label htmlFor={id}>Function name</Label>
          <Input id={id} value={name} maxLength={63} disabled={busy} placeholder="hello-world"
            onChange={e => setName(e.target.value)} aria-invalid={!!name && !validName(name)} /></div>
        <div className="min-w-0 space-y-1"><Label htmlFor={id + '-file'}>Source file</Label>
          <Input id={id + '-file'} key={inputKey} type="file" multiple accept=".ts" disabled={busy}
            onChange={e => setFiles(Array.from(e.target.files ?? []))} aria-invalid={invalidFile} /></div>
        <Button size="lg" disabled={!canStage} onClick={() => void save()}>Upload version</Button>
      </div>
      {name && !validName(name) && <p className={hint}>Use lowercase letters, digits and internal hyphens. The names main and health are reserved.</p>}
      {invalidFile && <p role="alert">Choose a nonempty index.ts and up to 15 unique modules within 16 KiB. Use letters, digits, underscores and internal hyphens in file names.</p>}
      <p className={hint}>{rows.length}/64 versions · {active.length}/8 functions selected. To switch or roll back, select a saved version for the next startup.</p>
      {locked && <p className={hint}>{apps.isSuccess && apps.data && !apps.isFetching ?
        'Stop all apps for this server before changing versions.' : 'Waiting for confirmed app status. Refresh versions before changing the selection.'}</p>}
      {apps.isSuccess && <>
        <Button variant="outline" size="sm" disabled={busy} onClick={() => setReview(!review)}>
          {review ? 'Hide seat versions' : 'Review seat versions'}
        </Button>
        {review && <div className="space-y-1 text-[13px] text-muted-foreground">
          <p>With seat-only gateways, move traffic away and stop each gateway before updating its apps. Restart and check it before moving to the next seat. With shared routes, stop all gateways until every seat matches. To roll back, set the earlier version as target.</p>
          {online && <Button size="sm" variant="outline" onClick={() => setBatch(online)}>Review managed rollout</Button>}
          {rollback && <Button size="sm" variant="outline" onClick={() => setBatch(rollback)}>Review managed rollback</Button>}
          {candidate && <Button size="sm" variant="outline" onClick={() => setBatch(candidate)}>Review isolated rollout</Button>}
          {seats.isSuccess && !seats.isFetching && !busy && !apps.isFetching && seats.data.progress.map(p =>
            <div key={p.seat} className="break-all"><p>Last rollout · {p.seat} · {p.name} · {p.previous.slice(0, 12)} → {p.target.slice(0, 12)} · {current(p.name) === p.target ?
              recoverySteps[p.step] : 'Target changed. Refresh versions before continuing.'}</p>
              {rolloutCandidate(p) && <Button size="sm" variant="outline"
                onClick={() => setDrain({ checkpoint: p, gateway: rolloutCandidate(p)! })}>{p.drainedId ? 'Resume rollout on ' : 'Drain gateway on '}{p.seat}</Button>}
            </div>)}
          {seats.isError ? <p role="alert">Refresh versions to check seat assignments.</p> : seats.data?.assignments.map(s =>
            <p key={s.seat} className="break-all">Seat {s.seat} · {s.releases.map(r => r.name + ' ' + r.sha256.slice(0, 12) +
              (current(r.name) === r.sha256 ? ' (target)' : ' (restart required)')).join(', ') || 'No functions'}</p>)}
        </div>}
      </>}
      {rows.map(v => <div key={v.name + v.sha256} className="flex flex-wrap items-center justify-between gap-2 border-t pt-2">
        <div className="min-w-0 flex-1 basis-52">
          <p className="break-all text-sm font-medium">{v.name} {v.active && <Badge variant="secondary">Selected</Badge>}</p>
          <time dateTime={v.createdAt} className={hint}>{new Date(v.createdAt).toLocaleString()}</time>
          <code className="block break-all text-xs text-muted-foreground">{v.sha256}</code>
          {v.operationId && <p className={hint + ' break-all'}>Upload operation {v.operationId}</p>}
        </div>
        <Button size="sm" variant="outline" disabled={!canChange || (!current(v.name) && active.length >= 8)}
          aria-label={(v.active ? 'Disable ' : 'Select ') + v.name + ' ' + v.sha256.slice(0, 12)}
          onClick={() => setSelection({ name: v.name, sha256: v.active ? '' : v.sha256, expected: current(v.name) })}>
          {v.active ? 'Disable' : 'Select version'}</Button>
        {review && !v.active && current(v.name) && <Button size="sm" variant="outline" disabled={!canRoll}
          aria-label={'Target ' + v.name + ' ' + v.sha256.slice(0, 12)}
          onClick={() => setSelection({ rollout: true, name: v.name, sha256: v.sha256, expected: current(v.name) })}>Set target</Button>}
        {!v.active && <Button size="sm" variant="destructive" disabled={!canRemove(v)}
          aria-label={'Delete ' + v.name + ' ' + v.sha256.slice(0, 12)}
          onClick={() => setSelection({ remove: v })}>Delete version</Button>}
      </div>)}
    </>}
    {notice && <p role={notice.error ? 'alert' : 'status'} className={hint}>{notice.text}</p>}
    {batch && <AlertDialog open onOpenChange={value => { if (!value) setBatch(undefined) }}>
      <AlertDialogContent>
        <AlertDialogHeader>
          <AlertDialogTitle>{batch.rollbackFrom ? 'Roll back seats ' : 'Update seats '}{batch.seats.map(m => m.seat).join(', ')}?</AlertDialogTitle>
          <AlertDialogDescription>
            {batch.rollbackFrom && <span className="block break-all">Replace target {batch.rollbackFrom} with the previous version and roll it out to all listed seats.</span>}
            {batch.managed && <span className="block">Required upstream confirmations: {batch.edgeCount}</span>}
            {batch.managed ? 'Confirm all client traffic uses the managed upstreams. Manager will check remaining replica counts and drain each seat before updating it. A failed seat can remain isolated.' :
              'Remove upstream traffic from all listed seats for the entire maintenance window.'}{' '}
            Manager will recover an interrupted seat first, skip matching versions and verify each gateway before proceeding.
            A failure stops the batch and keeps completed changes.
            <span className="block break-all">{batch.name} · {batch.target}</span>
          </AlertDialogDescription>
        </AlertDialogHeader>
        <AlertDialogFooter>
          <AlertDialogCancel>Cancel</AlertDialogCancel>
          <AlertDialogAction disabled={!reviewed} onClick={() => void runBatch()}>{batch.rollbackFrom ? 'Start managed rollback' : batch.managed ? 'Start managed rollout' : 'All traffic isolated, start rollout'}</AlertDialogAction>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>}
    {drain && <AlertDialog open onOpenChange={value => { if (!value) setDrain(undefined) }}>
      <AlertDialogContent>
        <AlertDialogHeader>
          <AlertDialogTitle>{drain.checkpoint.drainedId ? 'Resume rollout on ' : 'Drain gateway on '}{drain.checkpoint.seat}?</AlertDialogTitle>
          <AlertDialogDescription>{drain.checkpoint.drainedId ?
            'Keep upstream traffic off this seat. Manager will verify a peer, replace the old app if needed, and restore the local gateway.' :
            'Remove this seat from upstream traffic first. Manager will verify another gateway, then drain and stop this gateway. The app will keep running.'}
            <span className="block break-all">{drain.checkpoint.name} · {drain.checkpoint.target}</span>
          </AlertDialogDescription>
        </AlertDialogHeader>
        <AlertDialogFooter>
          <AlertDialogCancel>Cancel</AlertDialogCancel>
          <AlertDialogAction disabled={rolloutCandidate(drain.checkpoint) !== drain.gateway}
            onClick={() => void applySeatAction()}>{drain.checkpoint.drainedId ? 'Resume this seat' : 'Traffic moved, drain gateway'}</AlertDialogAction>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>}
    {removing && <AlertDialog open onOpenChange={value => { if (!value) setSelection(undefined) }}>
      <AlertDialogContent>
        <AlertDialogHeader>
          <AlertDialogTitle>Delete this version of {removing.name}?</AlertDialogTitle>
          <AlertDialogDescription>
            This removes the saved source from Manager and frees one version slot. To use it again, upload the file again.
            Files already stored on nodes will remain.
            <span className="mt-2 block break-all">SHA-256 {removing.sha256}</span>
          </AlertDialogDescription>
        </AlertDialogHeader>
        <AlertDialogFooter>
          <AlertDialogCancel>Cancel</AlertDialogCancel>
          <AlertDialogAction disabled={!canRemove(removing)} onClick={() => void save({ remove: removing })}>Confirm deletion</AlertDialogAction>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>}
    {selection && 'expected' in selection && <AlertDialog open onOpenChange={value => { if (!value) setSelection(undefined) }}>
      <AlertDialogContent>
        <AlertDialogHeader>
          <AlertDialogTitle>{selection.rollout ? 'Set deployment target' : selection.sha256 ? 'Select version' : 'Disable function'} for {selection.name}?</AlertDialogTitle>
          <AlertDialogDescription>{selection.rollout ? 'Running apps keep their versions. Restart each seat separately before restoring gateways.' : 'Changes apply to all seats at the next app startup.'}
            {selection.expected && <span className="mt-2 block break-all">Current SHA-256 {selection.expected}</span>}
            {selection.sha256 && <span className="mt-2 block break-all">New SHA-256 {selection.sha256}</span>}
          </AlertDialogDescription>
        </AlertDialogHeader>
        <AlertDialogFooter>
          <AlertDialogCancel>Cancel</AlertDialogCancel>
          <AlertDialogAction disabled={!(selection.rollout ? canRoll : canChange) || current(selection.name) !== selection.expected} onClick={() => void save(selection)}>Confirm change</AlertDialogAction>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>}
  </div>
}
