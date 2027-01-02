import { sessionQueryOptions } from '@/api/session'
import { useComputePolicy, workloadKey } from '../ha/ComputePanel'
import { useQuery } from '@tanstack/react-query'
import { apiFetch } from '@/api/client'
import type { Project } from '@/api/types'
import { useAllocationList } from '../ha/useAllocations'
import { matchesAllocation, useServerList } from '../ha/useServers'
import { useRecoveryList } from '../ha/RecoveredClusters'
import { useElasticSnapshot } from '../ha/ElasticPanel'

export type ProjectRow = {
  name: string
  detail: string
  href: string
  cluster: boolean
  status: string
  single?: Project
  observation?: {mode: "H" | "S"; project?: Project; sampled: number; error?: unknown}
}

export function useProjectInventory(enabled: boolean, elastic: boolean, compute: boolean, list = true) {
  const session = useQuery({ ...sessionQueryOptions(), enabled: false }).data
  const binding = session?.k3sSocial
  const native = enabled && session?.haPreflight === true
  const projects = useQuery({ enabled: list, queryKey: ['projects'], queryFn: () => apiFetch<{ projects: Project[] }>('/api/projects') })
  const allocations = useAllocationList(native)
  const servers = useServerList(native)
  const recovery = useRecoveryList(native)
  const snapshot = useElasticSnapshot(enabled && elastic)
  const policy = useComputePolicy(enabled && compute)
  // The closed project switcher does not need a second copy of the list.
  if (!list) return { rows: [], loading: false, errors: [] }
  const sources = [
    { label: 'Projects', query: projects },
    ...(native ? [
      { label: 'Cluster allocations', query: allocations },
      { label: 'Cluster identities', query: servers },
      { label: 'Recovery reports', query: recovery },
    ] : []),
    ...(enabled ? [
      ...(compute ? [{ label: 'Scaling policy', query: policy }] : []),
      ...(elastic ? [{ label: 'Cluster metrics', query: snapshot }] : []),
    ] : []),
  ]
  const rows: ProjectRow[] = []
  const reports = native ? recovery.data?.recoveries ?? [] : []
  for (const p of projects.data?.projects ?? []) {
    const cluster = p.deployment?.mode === 'ha'
    if (cluster && (p.id === binding?.id || !native || allocations.data?.some(a => p.id === 'ha.' + a.id))) continue
    if (cluster && reports.some(r => r.projectId === p.id)) continue
    rows.push({
      name: p.name, detail: p.domain ? 'https://' + p.domain : p.slug, cluster,
      href: '/projects/' + encodeURIComponent(p.id) + '/overview',
      observation: {mode:cluster ? "H" : "S", project:p, sampled:projects.dataUpdatedAt, error:projects.error},
      status: p.health, single: cluster ? undefined : p,
    })
  }
  if (native) {
    for (const a of allocations.data ?? []) {
      const inventory = servers.data
      const server = inventory?.servers.find(s => s.id === a.id)
      const valid = server && matchesAllocation(server, a)
      const status = !servers.isSuccess ? 'Unknown' : !server ? 'Allocated' : !valid ? 'Mismatch'
        : inventory?.pending[a.id] ? 'Updating' : inventory?.holds?.[a.id] ? 'Maintenance' : server.state
      rows.push({ observation:{mode:"H", sampled:servers.dataUpdatedAt,error:servers.error}, name: valid ? server.slug : a.scope, detail: a.plan.ingress.httpHost,
        cluster: true, href: '/projects/ha.' + a.id + '/overview', status })
    }
    for (const r of reports) {
      rows.push({ name: r.projectId, detail: 'Recovery · ' + r.controller, cluster: true,
        href: '/projects/ha.recovery-' + encodeURIComponent(r.projectId) + '/overview', status: recovery.isError ? 'Unknown' : r.state })
    }
  }
  if (enabled) {
    // The exporter identifies a namespace/application, not an allocation ID.
    // Never attach its controls to an unrelated project based on a similar name.
    const s = elastic && snapshot.data
    const bound = binding && s && binding.name === s.application && binding.namespace === s.namespace && binding.cluster === s.cluster
    if (binding) rows.push({ name: binding.name, detail: binding.api, cluster: true, href: '/projects/' + binding.id + '/overview',
      status: bound ? snapshot.isError || s.stale ? 'Stale' : s.pending ? 'Pending' : 'Monitored' : 'Connected' })
    if (s && !bound) rows.push({ name: s.application, detail: s.namespace + ' · ' + s.cluster, cluster: true,
      href: '/projects/ha.monitor-' + encodeURIComponent(s.namespace + '.' + s.application) + '/overview', status: snapshot.isError || s.stale ? 'Stale' : s.pending ? 'Pending' : 'Monitored' })
    const c = compute && policy.data
    if (c && !(binding && binding.name === c.application && binding.namespace === c.namespace) && (!s || workloadKey(s) !== workloadKey(c))) {
      rows.push({ name: c.application, detail: c.namespace, cluster: true,
        href: '/projects/ha.monitor-' + encodeURIComponent(c.namespace + '.' + c.application) + '/overview',
        status: policy.isError ? 'Unknown' : c.paused ? 'Scaling paused' : 'Scaling on' })
    }
  }
  return { rows, loading: sources.some(s => s.query.isLoading), errors: sources.filter(s => s.query.isError) }
}
