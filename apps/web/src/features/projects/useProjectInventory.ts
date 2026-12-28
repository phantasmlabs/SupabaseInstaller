import { useQuery } from '@tanstack/react-query'
import { apiFetch } from '@/api/client'
import type { Project } from '@/api/types'

export type ProjectRow = {
  name: string
  detail: string
  href: string
  status: string
  single: Project
}

export function useProjectInventory(enabled = true) {
  const projects = useQuery({ enabled, queryKey: ['projects'], queryFn: () => apiFetch<{ projects: Project[] }>('/api/projects') })
  const rows: ProjectRow[] = (projects.data?.projects ?? []).map(p => ({
    name: p.name, detail: p.domain ? 'https://' + p.domain : p.slug,
    href: '/projects/' + encodeURIComponent(p.id) + '/overview',
    status: p.health, single: p,
  }))
  return { rows, loading: projects.isLoading, errors: projects.isError ? [{ label: 'Projects', query: projects }] : [] }
}
