import { useQuery } from '@tanstack/react-query'
import { ExternalLink } from 'lucide-react'
import { useEffect } from 'react'
import { Navigate, useLocation, useParams } from 'react-router-dom'
import { apiFetch } from '@/api/client'
import type { Project } from '@/api/types'

function useStudio(projectId: string) {
  const project = useQuery({
    queryKey: ['project', projectId],
    queryFn: () => apiFetch<Project>('/api/projects/' + encodeURIComponent(projectId)),
    enabled: !!projectId,
    retry: false,
  })
  const data = project.data
  const domain = data?.domain
  const url = data?.services?.studio && data.status === 'RUNNING' && domain && /^[a-z0-9.-]+(:[0-9]+)?$/i.test(domain)
    ? 'https://' + domain + '/project/default' : ''
  return { url, loading: project.isPending }
}

export function StudioLink({ projectId }: { projectId: string }) {
  const { url } = useStudio(projectId)
  return url ? <a className="ml-auto mr-3 inline-flex shrink-0 items-center gap-1 rounded-md border border-border px-2 py-1 text-xs text-foreground hover:bg-muted" href={url} target="_blank" rel="noopener noreferrer" aria-label="Open Studio">
    <span className="hidden sm:inline">Open</span> Studio <ExternalLink size={13} />
  </a> : null
}

export function StudioRedirect() {
  const { projectId = '' } = useParams()
  const { url, loading } = useStudio(projectId)
  const storage = useLocation().pathname.replace(/\/$/, '').endsWith('/storage')
  const target = url + (storage ? '/storage/files' : '/auth/users')
  useEffect(() => {
    if (url) window.location.replace(target)
  }, [url, target])
  if (loading || url) return <main className="page">Opening Studio…</main>
  return <Navigate replace to={'/projects/' + encodeURIComponent(projectId) + (storage ? '/configuration?section=storage' : '/authentication/sign-in-providers')} />
}
