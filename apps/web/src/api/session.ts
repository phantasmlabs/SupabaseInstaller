import { queryOptions, useQuery } from '@tanstack/react-query'
import { apiFetch, setCSRFToken } from './client'

export interface SessionResponse {
  role?: 'admin'|'viewer'|'auditor'|'recovery'|'enrollment'
  mfa?: boolean
  username: string
  mustChangePassword: boolean
  csrfToken: string
  clusterEdition?: boolean
  haPreflight?: boolean
  elastic?: boolean
  compute?: boolean
  aliyun?: boolean
  sshDeploy?: boolean
  projectServers?: boolean
  projectCommands?: boolean
  k3sSocial?: { studioPort?: string; storage?: string; cluster?: string; id: string; namespace: string; name: string; api: string; site: string }
}

// AuthenticatedShell owns the request. Observing the cached capability
// should not rotate CSRF tokens or probe cluster routes on standalone.
export function useClusterEdition() {
  const session = useQuery({ ...sessionQueryOptions(), enabled: false }).data
  // Older Managers advertised only the native three-seat capability.
  return (session?.clusterEdition ?? session?.haPreflight) === true
}

export function useHAPreflight() {
  return useQuery({ ...sessionQueryOptions(), enabled: false }).data?.haPreflight === true
}

/** The sole session query definition; every observer shares CSRF synchronization. */
export function sessionQueryOptions() {
  return queryOptions({
    queryKey: ['session'] as const,
    queryFn: async () => {
      const current = await apiFetch<SessionResponse>('/api/session')
      setCSRFToken(current.csrfToken)
      return current
    },
  })
}
