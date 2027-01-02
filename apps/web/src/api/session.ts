import { queryOptions, useQuery } from '@tanstack/react-query'
import { apiFetch, setCSRFToken } from './client'

export interface SessionResponse {
  viewId?: string
  role?: 'admin'|'viewer'|'auditor'|'recovery'|'enrollment'
  mfa?: boolean
  username: string
  mustChangePassword: boolean
  csrfToken: string
  remoteNodes?: boolean
  k3sSocial?: { studioPort?: string; storage?: string; cluster?: string; id: string; namespace: string; name: string; api: string; site: string }
}

// AuthenticatedShell owns the request. Observing the cached capability
// should not rotate CSRF tokens or probe cluster routes on standalone.
export function useRemoteNodes() {
  return useQuery({ ...sessionQueryOptions(), enabled: false }).data?.remoteNodes === true
}

// A CSRF refresh is not a change of principal. Never key a query or
// component by a secret. All other capabilities belong to this view.
export function sessionView(session?: SessionResponse) {
  if (!session) return ''
  const { csrfToken: _, ...view } = session
  return JSON.stringify(view)
}

/** The sole session query definition; every observer shares CSRF synchronization. */
export function sessionQueryOptions() {
  return queryOptions({
    queryKey: ['session'] as const,
    queryFn: async ({ client }) => {
      const previous = client.getQueryData<SessionResponse>(['session'])
      const current = await apiFetch<SessionResponse>('/api/session')
      if (previous && sessionView(previous) !== sessionView(current)) {
        client.removeQueries({ predicate: query => query.queryKey[0] !== 'session' })
        client.getMutationCache().clear()
      }
      setCSRFToken(current.csrfToken)
      return current
    },
  })
}

export const setupStatus = queryOptions({
  queryKey: ['setup-status'],
  queryFn: () => apiFetch<{ required: boolean; loginRequired?: boolean; turnstileSiteKey?: string }>('/api/setup/status'),
  retry: 1,
})
