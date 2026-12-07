import { useState } from 'react'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import type { QueryClient } from '@tanstack/react-query'
import { ChevronDown, Eraser, Pause, Play, RefreshCw, RotateCw, Trash2 } from 'lucide-react'
import { useNavigate } from 'react-router-dom'
import { apiFetch } from '../../api/client'
import type { Project, WorkspaceCleanupResult } from '../../api/types'
import { toast } from 'sonner'
import { DeleteProjectDialog } from './DeleteProjectDialog'
import { Button } from '@/components/ui/button'
import { Alert } from '@/components/ui/alert'
import { Checkbox } from '@/components/ui/checkbox'
import { AlertDialog, AlertDialogAction, AlertDialogCancel, AlertDialogContent, AlertDialogDescription, AlertDialogFooter, AlertDialogHeader, AlertDialogTitle } from '@/components/ui/alert-dialog'
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuSeparator, DropdownMenuTrigger } from '@/components/ui/dropdown-menu'

type LifecycleAction = 'start' | 'stop' | 'restart'

export async function refreshProjectQueriesAfterDelete(queryClient: Pick<QueryClient, 'cancelQueries' | 'removeQueries' | 'invalidateQueries'>, projectId: string) {
  await queryClient.cancelQueries({ queryKey: ['project', projectId] })
  await queryClient.cancelQueries({ queryKey: ['project-configuration', projectId] })
  queryClient.removeQueries({ queryKey: ['project', projectId] })
  queryClient.removeQueries({ queryKey: ['project-configuration', projectId] })
  await queryClient.invalidateQueries({ queryKey: ['projects'] })
}

const actionLabels: Record<LifecycleAction, string> = {
  start: 'Starting Project',
  stop: 'Stopping Project',
  restart: 'Restarting Project',
}

export function LifecycleActions({ project, onSyncOfficialRuntime }: { project: Project; onSyncOfficialRuntime?: () => void }) {
  const navigate = useNavigate()
  const queryClient = useQueryClient()
  const [message, setMessage] = useState('')
  const [deleteOpen, setDeleteOpen] = useState(false)
  const [cleanupOpen, setCleanupOpen] = useState(false)
  const [clearDenoCache, setClearDenoCache] = useState(false)
  const [clearContainerLogs, setClearContainerLogs] = useState(false)
  const lifecycle = useMutation({
    mutationFn: (action: LifecycleAction) => apiFetch<{ projectId: string; operationId: string }>(`/api/projects/${project.id}/${action}`, { method: 'POST' }),
    onMutate: (action) => setMessage(actionLabels[action]),
    onSuccess: () => queryClient.invalidateQueries({ queryKey: ['project', project.id] }),
  })
  const retry = useMutation({
    mutationFn: () => apiFetch<{ projectId: string; operationId: string }>(`/api/projects/${project.id}/retry`, { method: 'POST' }),
    onMutate: () => setMessage('Retrying Project…'),
    onSuccess: async () => {
      await queryClient.invalidateQueries({ queryKey: ['project', project.id] })
      await queryClient.invalidateQueries({ queryKey: ['projects'] })
      setMessage('Project retry queued')
    },
  })
  const remove = useMutation({
    mutationFn: ({ mode, confirmation }: { mode: 'runtime' | 'data'; confirmation: string }) => apiFetch(`/api/projects/${project.id}`, { method: 'DELETE', body: JSON.stringify({ mode, confirmation }) }),
    onSuccess: async () => {
      await refreshProjectQueriesAfterDelete(queryClient, project.id)
      toast.success('Project deleted')
      navigate('/projects', { replace: true })
    },
    onError: (error) => toast.error(error.message),
  })
  const cleanup = useMutation({
    mutationFn: () => apiFetch<WorkspaceCleanupResult>(`/api/projects/${encodeURIComponent(project.id)}/workspace/cleanup`, {
      method: 'POST',
      body: JSON.stringify({ clearDenoCache, clearContainerLogs }),
    }),
    onSuccess: (result) => {
      queryClient.removeQueries({ queryKey: ['function-logs', project.id] })
      void queryClient.invalidateQueries({ queryKey: ['project', project.id] })
      const removed = [
        countRemoved(result.functionLogs, 'function log entry', 'function log entries'),
        countRemoved(result.functionLogFiles, 'function log file', 'function log files'),
        countRemoved(result.temporaryDirectories, 'temporary directory', 'temporary directories'),
        result.denoCacheCleared ? 'the Deno cache' : '',
        countRemoved(result.containerLogsCleared, 'container log history', 'container log histories'),
      ].filter(Boolean)
      setMessage(removed.length ? `Cleared ${new Intl.ListFormat().format(removed)}.` : 'No workspace artifacts were removed.')
      setCleanupOpen(false)
    },
  })

  return (
    <div className="lifecycle-wrap">
      <div className="lifecycle-actions">
        <DropdownMenu>
          <DropdownMenuTrigger render={<Button type="button" variant="secondary" aria-label="Actions" />}>
            Actions <ChevronDown className="size-4" />
          </DropdownMenuTrigger>
          <DropdownMenuContent className="project-actions-menu" align="end" sideOffset={8}>
            {project.status === 'FAILED' && <DropdownMenuItem disabled={retry.isPending} onClick={() => retry.mutate()}><RotateCw /> {retry.isPending ? 'Retrying Project…' : 'Retry Project'}</DropdownMenuItem>}
            {project.status === 'STOPPED' && <DropdownMenuItem disabled={lifecycle.isPending} onClick={() => lifecycle.mutate('start')}><Play /> {lifecycle.isPending ? 'Starting Project…' : 'Start Project'}</DropdownMenuItem>}
            {['RUNNING', 'DEGRADED'].includes(project.status) && <>
              <DropdownMenuItem disabled={lifecycle.isPending} onClick={() => lifecycle.mutate('stop')}><Pause /> {lifecycle.isPending ? 'Stopping Project…' : 'Stop Project'}</DropdownMenuItem>
              <DropdownMenuItem disabled={lifecycle.isPending} onClick={() => lifecycle.mutate('restart')}><RotateCw /> {lifecycle.isPending ? 'Restarting Project…' : 'Restart Project'}</DropdownMenuItem>
            </>}
            {onSyncOfficialRuntime && <DropdownMenuItem onClick={onSyncOfficialRuntime}><RefreshCw /> Update Supabase runtime</DropdownMenuItem>}
            <DropdownMenuItem disabled={cleanup.isPending || ['DRAFT', 'INSTALLING', 'DELETING'].includes(project.status)} onClick={() => {
              cleanup.reset()
              setClearDenoCache(false)
              setClearContainerLogs(false)
              setCleanupOpen(true)
            }}><Eraser /> Clean project workspace</DropdownMenuItem>
            <DropdownMenuSeparator />
            <DropdownMenuItem variant="destructive" onClick={() => setDeleteOpen(true)}><Trash2 /> Delete Project</DropdownMenuItem>
          </DropdownMenuContent>
        </DropdownMenu>
      </div>
      {message && <span className="action-status" role="status">{message}</span>}
      {cleanup.data && cleanup.data.warnings.length > 0 && <Alert variant="destructive">{cleanup.data.warnings.join(' ')}</Alert>}
      {(lifecycle.error || retry.error || remove.error) && <Alert variant="destructive">{(lifecycle.error ?? retry.error ?? remove.error)?.message}</Alert>}
      <AlertDialog open={cleanupOpen} onOpenChange={(open) => { if (!cleanup.isPending) setCleanupOpen(open) }}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Clean project workspace?</AlertDialogTitle>
            <AlertDialogDescription>Permanently delete retained Edge Function logs and abandoned deployment files for {project.name}. Database data, Storage files, and deployed function versions are kept.</AlertDialogDescription>
          </AlertDialogHeader>
          <div className="grid gap-3">
            <div className="grid grid-cols-[auto_1fr] items-start gap-2 text-sm">
              <Checkbox id="workspace-deno-cache" checked={clearDenoCache} onCheckedChange={setClearDenoCache} disabled={cleanup.isPending} aria-describedby="workspace-deno-cache-help" />
              <div><label htmlFor="workspace-deno-cache">Clear the Deno dependency cache</label><p id="workspace-deno-cache-help" className="text-xs text-muted-foreground">Briefly stops running Edge Functions and rebuilds dependencies on demand.</p></div>
            </div>
            <div className="grid grid-cols-[auto_1fr] items-start gap-2 text-sm">
              <Checkbox id="workspace-container-logs" checked={clearContainerLogs} onCheckedChange={setClearContainerLogs} disabled={cleanup.isPending} aria-describedby="workspace-container-logs-help" />
              <div><label htmlFor="workspace-container-logs">Clear Docker container logs</label><p id="workspace-container-logs-help" className="text-xs text-muted-foreground">Recreates this project’s containers. Running services will be briefly unavailable.</p></div>
            </div>
          </div>
          {cleanup.error && <Alert variant="destructive">{cleanup.error.message}</Alert>}
          <AlertDialogFooter>
            <AlertDialogCancel disabled={cleanup.isPending}>Cancel</AlertDialogCancel>
            <AlertDialogAction variant="destructive" disabled={cleanup.isPending} onClick={() => cleanup.mutate()}>{cleanup.isPending ? 'Cleaning…' : 'Clean workspace'}</AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
      <DeleteProjectDialog project={project} open={deleteOpen} busy={remove.isPending} onClose={() => setDeleteOpen(false)} onDelete={(mode, confirmation) => remove.mutate({ mode, confirmation })} />
    </div>
  )
}

function countRemoved(count: number, singular: string, plural: string) {
  return count ? `${count.toLocaleString()} ${count === 1 ? singular : plural}` : ''
}
