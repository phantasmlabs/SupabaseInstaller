import { useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { apiFetch } from '@/api/client'
import { Alert } from '@/components/ui/alert'
import { Button } from '@/components/ui/button'
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import type { WorkerAccess } from './WorkerAccess'
import { useWorkerChecking } from './WorkerSession'
import { WorkerChange } from './WorkerChange'

type Props = { access: WorkerAccess; projectId: string }

export function WorkerEdge({ access, projectId, variablesOnly = false }: Props & { variablesOnly?: boolean }) {
  const head = access.change
  const permissions = access.allowed ?? []
  const dispatcher = access.logs || access.variables || permissions.some(p => p.endsWith('Dispatcher'))
  const deleted = !variablesOnly && permissions.includes('restore') ? head?.deleted ?? [] : []
  if (!head || (!dispatcher && deleted.length === 0)) return variablesOnly ?
    <Alert>Function variable access has not been granted. Existing values are unchanged.</Alert> : null
  const names = Array.from(new Set([...(head.variables ?? []), ...(head.variableHistory ?? [])])).sort()
  return <section className="mb-5 grid gap-4 rounded-lg border px-5 py-4 text-sm" aria-label="Edge Function controls">
    {dispatcher && <div className="flex flex-wrap items-center gap-3">
      <div className="mr-auto"><h2 className="font-medium">{head.managed ? 'Managed' : 'Original'} dispatcher</h2>
        {!head.managed && <p className="text-muted-foreground">Enable the managed dispatcher to use variables and invocation logs.</p>}
      </div>
      <WorkerChange access={access} projectId={projectId} kind={head.managed ? 'restoreDispatcher' : 'enableDispatcher'} name="dispatcher" />
    </div>}
    {access.variables && head.managed && <div className="grid gap-3">
      <div className="flex flex-wrap items-center gap-3"><h2 className="mr-auto font-medium">Shared variables</h2>
        <WorkerChange access={access} projectId={projectId} kind="setVariable" />
      </div>
      {names.length === 0 && <p className="text-muted-foreground">No Worker variables.</p>}
      {names.map(name => <div className="flex flex-wrap items-center gap-2" key={name}>
        <code className="break-all">{name}</code>
        <span className="mr-auto text-muted-foreground">{head.variables?.includes(name) ? 'Set' : 'Removed'}</span>
        <WorkerChange access={access} projectId={projectId} name={name} kind="rollbackVariable" />
        <WorkerChange access={access} projectId={projectId} name={name} kind="removeVariable" />
      </div>)}
    </div>}
    {deleted.length > 0 && <div className="grid gap-3"><h2 className="font-medium">Deleted functions</h2>
      {deleted.map(name => <div className="flex flex-wrap items-center justify-between gap-2" key={name}>
        <span>{name}</span><WorkerChange access={access} projectId={projectId} name={name} kind="restore" />
      </div>)}
    </div>}
  </section>
}

type Invocations = { head: string; logs: { at: string; status: number }[] }
export function WorkerLogs({ projectId, access, name }: Props & { name: string }) {
  const checking = useWorkerChecking()
  const [open, setOpen] = useState(false)
  const head = access.change
  const granted = !!(access.logs && head?.managed && access.allowed?.includes('logs'))
  const query = useQuery({
    queryKey: ['worker-logs', projectId, access.revision, head?.head, name],
    queryFn: ({ signal }) => apiFetch<Invocations>('/api/projects/' + projectId + '/worker-logs/' + encodeURIComponent(name), { signal }),
    enabled: granted && open && !checking, retry: false, gcTime: 0, refetchOnWindowFocus: false,
  })
  if (!granted) return null
  return <Dialog open={open} onOpenChange={setOpen}>
    <Button size="sm" variant="outline" disabled={checking} onClick={() => setOpen(true)}>View logs</Button>
    <DialogContent>
      <DialogHeader><DialogTitle>Invocations · {name}</DialogTitle>
        <DialogDescription>Up to 40 recent calls from current replicas. Request bodies and console output are excluded.</DialogDescription>
      </DialogHeader>
      {checking || query.isFetching ? <p role="status">Verifying invocation source…</p> :
        query.error || !query.data || query.data.head !== head?.head ? <Alert variant="destructive">Refresh Worker access to verify the current release.</Alert> :
          query.data.logs.length === 0 ? <p>No recent invocations.</p> :
            <ol className="max-h-80 overflow-y-auto text-sm tabular-nums">{query.data.logs.map(({ at, status }, i) =>
              <li key={at + i} className="flex justify-between gap-4 border-b py-2">
                <time dateTime={at}>{new Date(at).toLocaleString()}</time>
                <span className={status >= 400 ? 'text-destructive' : undefined}>HTTP {status}</span>
              </li>)}</ol>}
    </DialogContent>
  </Dialog>
}
