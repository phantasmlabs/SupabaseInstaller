import { queryOptions, type QueryClient } from '@tanstack/react-query'
import type { LoaderFunctionArgs } from 'react-router-dom'
import { apiFetch } from './client'
import type { SessionResponse } from './session'
import type { FunctionSummary, HostResources, Project } from './types'
import type { ConfigurationSnapshot } from '../features/project/configuration/types'

type Settings = ConfigurationSnapshot & {
  connectionBudget?: { headroom: number }
  projectUrl?: string
  anonKey?: string
}

export const projectsQuery = queryOptions({
  queryKey: ['projects'],
  queryFn: () => apiFetch<{ projects: Project[] }>('/api/projects'),
})

export const resourcesQuery = queryOptions({
  queryKey: ['host-resources'],
  queryFn: () => apiFetch<HostResources>('/api/host/resources'),
  staleTime: 30_000,
  retry: false,
})

export function functionsQuery(id: string) {
  return queryOptions({
    queryKey: ['project-functions', id],
    queryFn: () => apiFetch<{ functions: FunctionSummary[]; enabled: boolean }>(
      '/api/projects/' + encodeURIComponent(id) + '/functions'),
    enabled: Boolean(id),
  })
}

export function settingsQuery(id: string) {
  return queryOptions({
    queryKey: ['project-configuration', id],
    queryFn: async () => {
      const value = await apiFetch<Settings>('/api/projects/' + encodeURIComponent(id) + '/configuration')
      if (value.readOnlyValues) throw new Error('This deployment requires its original Manager.')
      return value
    },
  })
}

// A static router loader starts the same query while the lazy route downloads.
// The page owns loading and errors. Never await it here or fetch on hover.
export function startWorkspaceRead(client: QueryClient | undefined, page: 'projects' | 'functions' | 'settings') {
  return ({ params, request }: Pick<LoaderFunctionArgs, "params" | "request">) => {
    if (!client || request.signal.aborted) return null
    const session = client.getQueryState<SessionResponse>(['session'])
    if (session?.status !== 'success' || session.data?.role !== 'admin' || session.data.mustChangePassword) return null
    if (page === 'projects') {
      void client.prefetchQuery(projectsQuery)
      void client.prefetchQuery(resourcesQuery)
      return null
    }
    const id = params.projectId
    if (!id || id.startsWith('ha.')) return null
    if (page === 'functions') void client.prefetchQuery(functionsQuery(id))
    else if (!new URL(request.url).searchParams.has('section')) void client.prefetchQuery(settingsQuery(id))
    return null
  }
}
