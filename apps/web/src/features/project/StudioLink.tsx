import { useQuery } from '@tanstack/react-query'
import { ExternalLink } from 'lucide-react'
import { useEffect } from 'react'
import { Navigate, useLocation, useParams } from 'react-router-dom'
import { apiFetch } from '@/api/client'
import { sessionQueryOptions } from '@/api/session'
import type { Project } from '@/api/types'

function useStudio(projectId: string) {
  const binding = useQuery({ ...sessionQueryOptions(), enabled: false }).data?.k3sSocial
  const cluster = projectId.startsWith('ha.')
  const project = useQuery({
    queryKey: ['project', projectId],
    queryFn: () => apiFetch<Project>('/api/projects/' + encodeURIComponent(projectId)),
    enabled: !!projectId && !cluster,
    retry: false,
  })
  const config = useQuery<{configuration:{ services:{studio:boolean} }}>({
    queryKey: ['project-configuration', projectId], enabled: false,
  }).data
  const data = project.data
  const host = window.location.hostname
  if (cluster) {
    const available = config?.configuration?.services?.studio !== false && binding?.id === projectId && binding.namespace === 'docker' &&
      binding.studioPort && host === '127.0.0.1' && window.location.protocol === 'http:'
    return { url: available ? 'http://127.0.0.1:' + binding.studioPort + '/project/default' : '', loading: false }
  }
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
