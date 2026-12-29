import { useQuery } from '@tanstack/react-query'
import { apiFetch } from '@/api/client'
import type { CloudState } from '../aliyun/AliyunPage'
import type { useProjectServers } from './AddServer'

export function useCloudInventory(enabled=true) {
  return useQuery({
    enabled, queryKey: ['host-aliyun'], gcTime: 0, retry: false,
    queryFn: ({signal}) => apiFetch<CloudState>('/api/host/aliyun', {signal}),
    refetchInterval: q => q.state.data?.busy ? 2500 : 30000,
  })
}

function privateIPv4(ip:string) {
  const parts=ip.split('.')
  if (parts.length!==4 || parts.some(p=>!/^([1-9]\d{0,2}|0)$/.test(p) || Number(p)>255)) return false
  const [a,b]=parts.map(Number)
  return a===10 || (a===172 && b>=16 && b<=31) || (a===192 && b===168)
}

export function serverCandidates(data:CloudState | undefined, live:ReturnType<typeof useProjectServers>, filter='') {
  const hosts = data?.inventory ?? data?.hosts ?? []
  const needle = filter.trim().toLowerCase()
  const seen = new Set<string>()
  const ambiguous = new Set<string>()
  for (const host of hosts) {
    if (seen.has(host.ip)) ambiguous.add(host.ip)
    seen.add(host.ip)
  }
  function blocked(host:typeof hosts[number]) {
    if (!data?.connected) return 'Disconnected'
    const match=live.data?.nodes.find(n=>n.ip===host.ip && !!host.ip)
    return live.isError?'Cluster unavailable':!live.data?'Checking cluster…':
      ambiguous.has(host.ip)?'Ambiguous IP':
      match ? (match.control?'Control plane':'Already joined') :
      data.inventoryError?'Inventory unavailable':host.status!=='Running'?'Not running':
      !privateIPv4(host.ip)?'Private IP required':
      data.projects?.some(p=>p.existing===host.id)?'Reserved for another deployment':
      !live.data.ssh?'SSH unavailable':undefined
  }
  return hosts.filter(h => [h.name,h.id,h.zone,h.ip,h.status].join(' ').toLowerCase().includes(needle))
    .map(host=>({host,reason:blocked(host)}))
}
