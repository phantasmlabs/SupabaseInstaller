import { useState } from 'react'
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
type Kind = 'configure' | 'settingsRollback' | 'deploy' | 'rollback' | 'undoFirstDeploy'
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
const labels = { configure: 'Edit', settingsRollback: 'Restore value', deploy: 'Deploy function', rollback: 'Roll back', undoFirstDeploy: 'Undo first deployment' }

function archiveData(file: File) {
  if (!file.size || file.size > 512 * 1024) throw new Error('Choose a nonempty ZIP up to 512 KiB.')
  return new Promise<string>((resolve, reject) => {
    const reader = new FileReader()
    reader.onload = () => resolve(String(reader.result).split(',')[1])
    reader.onerror = () => reject(new Error('Unable to read the archive.'))
    reader.readAsDataURL(file)
  })
}

export function WorkerChange({ projectId, access, kind, name = '' }: Props) {
  const queryClient = useQueryClient()
  const [open, setOpen] = useState(false)
  const [filename, setFilename] = useState('')
  const [archive, setArchive] = useState<File>()
  const [value, setValue] = useState('')
  const [password, setPassword] = useState('')
  const [review, setReview] = useState<Review>()
  const [error, setError] = useState('')
  const [busy, setBusy] = useState(false)
  const [blocked, setBlocked] = useState(false)
  const head = access.change
  const setting = kind === 'configure' || kind === 'settingsRollback'
  const field = name as WorkerField
  if (!head || access.state !== 'grant' ||
    (setting && (!access.runtimeWrite || !head.budget || !access.writableFields.includes(field))) ||
    (kind === 'settingsRollback' && (!access.settingsRollback || !head.previous.includes(field))) ||
    (kind === 'undoFirstDeploy' && (!access.rollback || !access.undoFirstDeploy || head.undoFirst !== name)) ||
    (kind === 'deploy' && !access.deploy) || (kind === 'rollback' && !access.rollback)) return null
  const target = setting ? fieldLabels[field] : name || filename.trim()
  const toggle = (next: boolean) => {
    if (busy) return
    setOpen(next)
    setError('')
    setReview(undefined)
    setPassword('')
    setFilename('')
    setArchive(undefined)
    setValue(kind === 'configure' ? String(head.values[field]) : '')
    setBlocked(false)
  }
  const submit = async () => {
    if (busy || blocked) return
    setBusy(true)
    setError('')
    try {
      if (review && review.expires * 1000 <= Date.now()) throw new Error('Review expired. Close this dialog and start a new review.')
      const request = {
        revision: access.revision, head: head.head, kind, name: name || filename.trim(), value,
        ...(archive && { archive: await archiveData(archive) }),
        ...(review && { approval: review.approval, password }),
      }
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
      toast.success('Worker change verified at revision ' + result.revision)
      for (const key of ['project-functions', 'worker-access', 'project-configuration']) {
        void queryClient.invalidateQueries({ queryKey: [key, projectId] })
      }
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Unable to verify the change.')
      if (review) setBlocked(true)
    } finally {
      setPassword('')
      setBusy(false)
    }
  }
  return <Dialog open={open} onOpenChange={toggle}>
    <Button variant={kind === 'deploy' ? 'default' : 'outline'} size="sm" onClick={() => toggle(true)}>{labels[kind]}</Button>
    <DialogContent>
      <DialogHeader>
        <DialogTitle>{labels[kind]}{name ? ' · ' + target : ''}</DialogTitle>
        <DialogDescription>Only the user Functions deployment will roll. Project revision {head.revision}.</DialogDescription>
      </DialogHeader>
      {kind === 'undoFirstDeploy' && <Alert>This will stop serving {target}. The original source bundle will be restored and the published bundle retained.</Alert>}
      {setting && head.budget && <p className="text-sm text-muted-foreground">
        Overrides apply to all user functions with parallelism {head.budget.parallelism}. Approved gateway timeouts are {head.budget.totalMs} ms total
        and {head.budget.idleMs} ms idle. Restoring the last override returns to default parallelism.
      </p>}
      {error && <Alert variant="destructive">{error}</Alert>}
      {review ? <div className="grid gap-4 text-sm">
        <strong>Review change to {target}</strong>
        <dl className="grid gap-1 break-all">
          <dt className="text-muted-foreground">Current {setting ? 'value' : 'SHA256'}</dt><dd>{review.before}</dd>
          <dt className="text-muted-foreground">Proposed {setting ? 'value' : 'SHA256'}</dt><dd>{review.after}</dd>
        </dl>
        <p>Revision {review.revision} · Review expires at {new Date(review.expires * 1000).toLocaleTimeString()}</p>
        {!blocked && <label>Administrator password<Input type="password" autoComplete="current-password" disabled={busy}
          value={password} onChange={event => setPassword(event.target.value)} /></label>}
      </div> : kind === 'deploy' ? <div className="grid gap-4 text-sm">
        <label>Function name<Input value={filename} disabled={busy} onChange={event => setFilename(event.target.value)} /></label>
        <label>Function ZIP<Input type="file" accept=".zip" disabled={busy}
          onChange={event => setArchive(event.target.files?.[0])} /></label>
        <p>ZIP up to 512 KiB. Include index.ts and up to 15 helper modules, with 16 KiB total source. A matching name updates the active function.</p>
      </div> : kind === 'configure' ? <label>{target}<Input type="number" disabled={busy} value={value}
        onChange={event => setValue(event.target.value)} /></label> :
        <p>Review the previous version of {target} before restoring it.</p>}
      <DialogFooter>
        <Button disabled={busy} variant="outline" onClick={() => toggle(false)}>{blocked ? 'Close' : 'Cancel'}</Button>
        {!blocked && <Button disabled={busy || (review ? !password : !target || (kind === 'deploy' && !archive) ||
          (kind === 'configure' && (!value || value === String(head.values[field]))))} onClick={() => void submit()}>
          {busy ? (review ? 'Applying and verifying…' : 'Checking…') : review ? 'Confirm and apply' : 'Review change'}
        </Button>}
      </DialogFooter>
    </DialogContent>
  </Dialog>
}
