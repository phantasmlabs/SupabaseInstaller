import { useQuery } from '@tanstack/react-query'
import { projectsQuery } from '@/api/workspace'
import type { Project } from '@/api/types'

export type ProjectRow = {
  name: string
  detail: string
  href: string
  status: string
  single: Project
}

export function useProjectInventory() {
  const projects = useQuery(projectsQuery)
  const rows: ProjectRow[] = (projects.data?.projects ?? []).map(p => ({
    name: p.name, detail: p.domain ? 'https://' + p.domain : p.slug,
    href: '/projects/' + encodeURIComponent(p.id) + '/overview',
    status: p.health, single: p,
  }))
  return { rows, loading: projects.isLoading, errors: projects.isError ? [{ label: 'Projects', query: projects }] : [] }
}
