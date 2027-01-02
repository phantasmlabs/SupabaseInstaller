import { queryOptions, useQuery } from '@tanstack/react-query'
import { apiFetch } from '@/api/client'
import type { Starter, Member, Role } from './StarterRoles'
import type { Snapshot } from './ElasticPanel'
type Plan = {
  provider: 'ssh'; role?: Role; approval: string; expires: number
  host?: string; port?: number; user?: string; fingerprint?: string
}
export type ProjectServersState = {
  control?: {protocol:number; release:string; features:string[]}
  readOnly?: boolean
  health?: import('./ClusterHealth').HealthSample
  runtimeState?: 'running' | 'stopped' | 'deleted'
  busy: boolean; ssh: boolean; cluster: string
  starter?: Starter
  nodes: (Member & { uid?:string; drainable?:boolean; removable?:boolean; ip: string; ready: boolean; schedulable?: boolean; workloads?: Snapshot['nodes'][number]['workloads'] })[]
  plan?: Plan; phase?: 'idle' | 'planned' | 'joining' | 'joined' | 'failed' | 'draining' | 'drained'
  haStage?: 'mixed' | 'witness' | 'entry' | 'complete'
  progress?: string; resumeUID?:string
  error?: string; fingerprint?: string
}
export const projectServersEndpoint = (id:string) => '/api/projects/' + encodeURIComponent(id) + '/servers'
export function serverOptions(projectId?: string, cluster?: string) {
  return queryOptions({
    queryKey: ['project-servers',projectId], retry: false, gcTime: 0, enabled: !!projectId,
    queryFn: async ({ signal }) => {
      const data = await apiFetch<ProjectServersState>(projectServersEndpoint(projectId!), { signal })
      if (!data.cluster || (cluster && data.cluster !== cluster) || !Array.isArray(data.nodes)) throw new Error('Cluster identity changed.')
      return data
    },
    select: data => {
      if (cluster && data.cluster !== cluster) throw new Error('Cluster identity changed.')
      return data
    },
    refetchOnMount: q => q.state.data?.plan || q.state.data?.busy || q.state.data?.resumeUID ? 'always' : true,
    refetchInterval: q => q.state.data?.busy || q.state.data?.phase === 'joining' || q.state.data?.starter?.entry?.phase === 'deploying' ? 2500 : 15000,
  })
}
export function useProjectServers(projectId?: string, cluster?: string) {
  return useQuery(serverOptions(projectId, cluster))
}
