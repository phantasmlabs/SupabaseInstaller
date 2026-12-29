import { useLayoutEffect, useRef, useState } from 'react'
import { useWorkerChecking } from './WorkerSession'
import { useQueryClient } from '@tanstack/react-query'
import { toast } from 'sonner'
import { apiFetch } from '@/api/client'
import { Alert } from '@/components/ui/alert'
import { Button } from '@/components/ui/button'
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'
import type { WorkerAccess } from './WorkerAccess'

export const fieldLabels = { memoryLimitMb: 'Worker memory (MB)', workerTimeoutMs: 'Worker lifetime (ms)' }
export type WorkerField = keyof typeof fieldLabels
export const serviceLabels = {
  'auth.emailRate': 'Auth emails per hour',
  'auth.rateLimits.tokenRefresh': 'Auth token refresh rate',
  'storage.fileLimit': 'Storage upload limit (MiB)',
  'realtime.maxConcurrentUsers': 'Realtime concurrent users',
}
export type ServiceField = keyof typeof serviceLabels
type Kind = keyof typeof labels
type Review = {
  before: string
  after: string
  revision: number
  approval: string
  expires: number
  verified: boolean
}
type Props = {
  access: WorkerAccess
  projectId: string
  kind: Kind
  name?: string
}
const labels = {
  configure: 'Edit', settingsRollback: 'Restore value', service: 'Edit', serviceRollback: 'Restore value',
  deploy: 'Deploy function', rollback: 'Roll back', undoFirstDeploy: 'Undo first deployment',
  delete: 'Delete function', restore: 'Restore function', setVariable: 'Set variable',
  removeVariable: 'Remove variable', rollbackVariable: 'Restore variable',
  enableDispatcher: 'Enable managed dispatcher', restoreDispatcher: 'Restore original dispatcher',
}

const zipLimitKiB = 512
function archiveError(file: File) {
  const limit = zipLimitKiB * 1024
  if (!file.size) return 'The function ZIP is empty (0 bytes). Choose a nonempty ZIP.'
  if (file.size > limit) return `The function ZIP is ${file.size} bytes. The limit is ${zipLimitKiB} KiB (${limit} bytes).`
  return ''
}

function archiveData(file: File) {
  const problem = archiveError(file)
  if (problem) throw new Error(problem)
  return new Promise<string>((resolve, reject) => {
    const reader = new FileReader()
    reader.onload = () => resolve(String(reader.result).split(',')[1])
    reader.onerror = () => reject(new Error('Unable to read the archive.'))
    reader.readAsDataURL(file)
  })
}

export function WorkerChange({ projectId, access, kind, name = '' }: Props) {
  const queryClient = useQueryClient()
  const checking = useWorkerChecking()
  const canSend = useRef(false)
  useLayoutEffect(() => {
    canSend.current = !checking
    return () => { canSend.current = false }
  }, [checking])
  const [open, setOpen] = useState(false)
  const [filename, setFilename] = useState('')
  const [archive, setArchive] = useState<File>()
  const zipError = archive ? archiveError(archive) : ''
  const [value, setValue] = useState('')
  const [confirmation, setConfirmation] = useState('')
  const [password, setPassword] = useState('')
  const [review, setReview] = useState<Review>()
  const [error, setError] = useState('')
  const [busy, setBusy] = useState(false)
  const [blocked, setBlocked] = useState(false)
  const head = access.change
  const setting = kind === 'configure' || kind === 'settingsRollback'
  const field = name as WorkerField
  const service = kind === 'service' || kind === 'serviceRollback'
  const key = name as ServiceField
  const variable = kind.endsWith('Variable')
  const dispatcher = kind.endsWith('Dispatcher')
  const typed = kind === 'delete' || kind === 'removeVariable' || kind === 'rollbackVariable'
  const unit = setting || service ? 'value' : variable || dispatcher ? 'state' : 'SHA256'
  const current = service ? head?.services?.[key] : String(head?.values?.[field])
  const allowed = access.allowed ?? []
  if (!head || access.state !== 'grant' ||
    (service && (!access.runtimeWrite || !allowed.includes(key) || !current)) ||
    (kind === 'serviceRollback' && (!allowed.includes(kind) || !head.servicePrevious?.includes(key))) ||
    ((variable || dispatcher || kind === 'restore' || kind === 'delete') && !allowed.includes(kind)) ||
    (variable && !head.managed) ||
    (kind === 'restore' && !head.deleted?.includes(name)) ||
    (kind === 'removeVariable' && !head.variables?.includes(name)) ||
    (kind === 'rollbackVariable' && !head.variableHistory?.includes(name)) ||
    (kind === 'enableDispatcher' && head.managed) ||
    (kind === 'restoreDispatcher' && (!head.managed || !!head.variables?.length)) ||
    (setting && (!access.runtimeWrite || !head.budget || !access.writableFields.includes(field))) ||
    (kind === 'settingsRollback' && (!access.settingsRollback || !head.previous.includes(field))) ||
    (kind === 'undoFirstDeploy' && (!access.rollback || !access.undoFirstDeploy || head.undoFirst !== name)) ||
    (kind === 'deploy' && !access.deploy) || (kind === 'rollback' && !access.rollback)) return null
  const target = service ? serviceLabels[key] : setting ? fieldLabels[field] : name || filename.trim()
  const toggle = (next: boolean) => {
    if (busy) return
    setOpen(next)
    setError('')
    setReview(undefined)
    setPassword('')
    setFilename('')
    setArchive(undefined)
    setConfirmation('')
    setValue(kind === 'configure' || kind === 'service' ? current ?? '' : '')
    setBlocked(false)
  }
  const submit = async () => {
    if (busy || blocked || !canSend.current) return
    setBusy(true)
    setError('')
    try {
      if (review && review.expires * 1000 <= Date.now()) throw new Error('Review expired. Close this dialog and start a new review.')
      const request = {
        revision: access.revision, head: head.head, kind, name: name || filename.trim(), value,
        ...(archive && { archive: await archiveData(archive) }),
        ...(review && { approval: review.approval, password, ...(typed && { confirmName: confirmation }) }),
      }
      // Reading a ZIP is asynchronous. A refresh or unmount can intervene.
      if (!canSend.current) throw new Error('Worker access is being checked. Review again when ready.')
      const result = await apiFetch<Review>('/api/projects/' + projectId + '/worker-changes/' + (review ? 'apply' : 'plan'),
        { method: 'POST', body: JSON.stringify(request) })
      if (!review) {
        if (!result.approval || result.verified) throw new Error('No verified review available.')
        setReview(result)
        return
      }
      if (!result.verified || result.revision !== review.revision || result.after !== review.after) {
        throw new Error('Unexpected release. Inspect the Worker receipt before continuing.')
      }
      setOpen(false)
      setReview(undefined)
      setValue('')
      setConfirmation('')
      setArchive(undefined)
      toast.success('Worker change verified at revision ' + result.revision)
      for (const key of ['project-functions', 'worker-access', 'project-configuration']) {
        void queryClient.invalidateQueries({ queryKey: [key, projectId] })
      }
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Unable to verify the change.')
      if (variable) setValue('')
      if (review) setBlocked(true)
    } finally {
      setPassword('')
      setBusy(false)
    }
  }
  const dirty = !!(filename || archive || review || value !== (kind === 'configure' || kind === 'service' ? current : ''))
  return <Dialog open={open} disablePointerDismissal onOpenChange={(next, details) => {
    if (!next && dirty && details.reason === 'escape-key') return
    toggle(next)
  }}>
    <Button variant={kind === 'deploy' ? 'default' : 'outline'} className={typed && kind !== 'rollbackVariable' ? 'text-destructive' : undefined} size="sm" disabled={checking} onClick={() => toggle(true)}>{labels[kind]}</Button>
    <DialogContent>
      <DialogHeader>
        <DialogTitle>{labels[kind]}{name ? ' · ' + target : ''}</DialogTitle>
        <DialogDescription>{service
          ? key === 'realtime.maxConcurrentUsers' ? (allowed.includes('realtimeRecover')
            ? 'The limit changes without a restart. The Worker restores it automatically after a verified tenant rebuild. Conflicts block recovery.'
            : 'The limit changes without a restart. Restoring it after a tenant rebuild requires host approval.')
            : 'Only this service will roll. The current replica stays available until its replacement is ready.'
          : 'Only the user Functions deployment will roll.'} Project revision {head.revision}.</DialogDescription>
      </DialogHeader>
      {kind === 'delete' && <Alert>Requests to {target} will stop working. The current and previous source versions will be kept for recovery.</Alert>}
      {dispatcher && <Alert>The managed dispatcher supplies approved variables to all user functions and records invocation times and HTTP status codes. JWT checks stay enabled.</Alert>}
      {variable && <Alert>All user functions share these variables. Values are write-only. Restoring the first version removes the variable.</Alert>}
      {kind === 'undoFirstDeploy' && <Alert>This will stop serving {target}. The original source bundle will be restored and the published bundle retained.</Alert>}
      {setting && head.budget && <p className="text-sm text-muted-foreground">
        Overrides apply to all user functions with parallelism {head.budget.parallelism}. Approved gateway timeouts are {head.budget.totalMs} ms total
        and {head.budget.idleMs} ms idle. Restoring the last override returns to default parallelism.
      </p>}
      {checking && <p role="status">Rechecking Worker access… Changes are paused.</p>}
      {(zipError || error) && <Alert variant="destructive" className="[overflow-wrap:anywhere]">{zipError || error}</Alert>}
      {review ? <div className="grid gap-4 text-sm">
        <strong>Review change to {target}</strong>
        <dl className="grid gap-1 break-all">
          <dt className="text-muted-foreground">Current {unit}</dt><dd>{review.before}</dd>
          <dt className="text-muted-foreground">Proposed {unit}</dt><dd>{review.after}</dd>
        </dl>
        <p>Revision {review.revision} · Review expires at {new Date(review.expires * 1000).toLocaleTimeString()}</p>
        {typed && !blocked && <label>Type {target} to confirm<Input value={confirmation} disabled={busy} autoComplete="off"
          onChange={e => setConfirmation(e.target.value)} /></label>}
        {!blocked && <label>Administrator password<Input type="password" autoComplete="current-password" disabled={busy}
          value={password} onChange={event => setPassword(event.target.value)} /></label>}
      </div> : kind === 'deploy' ? <div className="grid gap-4 text-sm">
        <label>Function name<Input value={filename} disabled={busy} onChange={event => {
          setFilename(event.target.value)
          setError('')
        }} /></label>
        <label>Function ZIP<Input type="file" accept=".zip" disabled={busy}
          onChange={event => {
            setArchive(event.target.files?.[0])
            setError('')
          }} /></label>
        <p>ZIP up to {zipLimitKiB} KiB. Include index.ts and up to 64 helper .ts modules with unique names. Place them together at the ZIP root or in one folder matching the function name. Allow 256 KiB per function including module names and separators, and 768 KiB across active user functions. A matching name updates the active function.</p>
      </div> : kind === 'setVariable' ? <div className="grid gap-4 text-sm">
        <label>Variable name<Input value={filename} autoComplete="off" maxLength={63} placeholder="APP_TOKEN" disabled={busy}
          onChange={e => setFilename(e.target.value)} /></label>
        <label>New value<Input type="password" autoComplete="new-password" value={value} disabled={busy}
          onChange={e => setValue(e.target.value)} /></label>
        <p>Use uppercase names. Enter up to 4,096 UTF-8 bytes. An existing name replaces its value.</p>
      </div> : kind === 'configure' || kind === 'service' ? <label>{target}<Input type="number" disabled={busy} value={value}
        onChange={event => setValue(event.target.value)} /></label> :
        <p>Review the proposed change to {target} before applying it.</p>}
      <DialogFooter>
        <Button disabled={busy} variant="outline" onClick={() => toggle(false)}>{blocked ? 'Close' : 'Cancel'}</Button>
        {!blocked && <Button disabled={checking || busy || (review ? !password || (typed && confirmation !== target) :
          !target || (kind === 'deploy' && (!archive || !!zipError)) || (kind === 'setVariable' && !value) ||
          ((kind === 'configure' || kind === 'service') && (!value || value === current)))} onClick={() => void submit()}>
          {busy ? (review ? 'Applying and verifying…' : 'Checking…') : review ? 'Confirm and apply' : 'Review change'}
        </Button>}
      </DialogFooter>
    </DialogContent>
  </Dialog>
}
