import { useQuery } from '@tanstack/react-query'
import { useState } from 'react'
import { AddServer, type useProjectServers } from './AddServer'
import { Cloud, Search } from 'lucide-react'
import { Input } from '@/components/ui/input'
import { Link } from 'react-router-dom'
import { apiFetch } from '@/api/client'
import type { SessionResponse } from '@/api/session'
import { Badge } from '@/components/ui/badge'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { serverCandidates, useCloudInventory } from './serverCandidates'

export function BoundProject({ binding }: { binding: NonNullable<SessionResponse['k3sSocial']> }) {
  const path = '/projects/' + encodeURIComponent(binding.id)
  const project = useQuery({
    queryKey: ['server-binding', binding.id], retry: false, gcTime: 0, refetchInterval: 30000,
    queryFn: ({signal}) => apiFetch<{health: string; services: Record<string, boolean>}>('/api'+path, {signal}),
  })
  return <Card>
    <CardHeader>
      <CardTitle className="flex items-center justify-between gap-2">
        <Link className="hover:underline" to={path+'/overview'}>{binding.name}</Link>
        <Badge variant="outline">{project.isError ? 'Unavailable' : project.data?.health || 'Checking…'}</Badge>
      </CardTitle>
      <p className="text-sm text-muted-foreground">{binding.api} · {binding.namespace}</p>
    </CardHeader>
    <CardContent className="flex flex-wrap gap-4 text-sm">
      {project.isSuccess && <span>{Object.values(project.data.services).filter(Boolean).length} active services</span>}
      <Link className="underline" to={path+'/overview'}>Open project</Link>
      <Link className="underline" to={path+'/infrastructure'}>Infrastructure</Link>
    </CardContent>
  </Card>
}

export function CloudInventory({binding,live}:{binding?:SessionResponse['k3sSocial'];live:ReturnType<typeof useProjectServers>}) {
  const state = useCloudInventory()
  const data = state.data
  const [filter,setFilter] = useState('')
  const rows = serverCandidates(data,live,filter)
  return <Card>
    <CardHeader>
      <CardTitle className="flex flex-wrap items-center justify-between gap-2">
        <span className="flex items-center gap-2"><Cloud className="size-4 text-primary"/>Alibaba Cloud</span>
        <Link className="text-sm font-medium underline" to="/aliyun">{data?.connected ? 'Manage ECS' : 'Connect RAM'}</Link>
      </CardTitle>
      {state.isPending ? <p role="status">Loading cloud inventory…</p> :
        state.isError ? <p role="alert">Cloud inventory unavailable.</p> :
        <p className="text-sm text-muted-foreground">{data?.connected ? data.region : 'Disconnected'}{data?.inventoryOnly ? ' · Read-only inventory' : data?.planOnly ? ' · Preview only' : ''}</p>}
    </CardHeader>
    {state.isSuccess && data?.connected && <CardContent className="divide-y text-sm">
      {binding && <p className="pb-2 text-muted-foreground">Select a running instance to join <strong>{binding.name}</strong> via SSH. Check the private network and host fingerprint before continuing.</p>}
      {data.inventoryError && <p role="alert">Cloud refresh failed. Showing the last available inventory.</p>}
      {data.inventoryAt && <p className="py-2 text-muted-foreground">ECS inventory · {new Date(data.inventoryAt*1000).toLocaleString()}</p>}
      <div className="relative my-2"><Search className="absolute top-2.5 left-3 size-4 text-muted-foreground" />
      <Input className="pl-9" aria-label="Search ECS" placeholder="Search by name, instance ID or private IP" value={filter} onChange={e=>setFilter(e.target.value)} /></div>
      {data.projects?.map(p => <div key={p.name} className="flex flex-wrap items-center justify-between gap-2 py-3">
        <span><strong>{p.name}</strong> · {p.origin} · {p.stage}</span>
        <span>{p.health && p.health.readyNodes+' / '+p.health.nodes+' nodes ready'}</span>
      </div>)}
      {rows.map(({host:h,reason}) => <div key={h.id} className="flex flex-wrap items-center justify-between gap-2 py-3">
        <div className="min-w-0 flex-1">
          <div className="flex flex-wrap items-center gap-2"><strong className="font-medium">{h.name}</strong>
            {h.status && <Badge variant={h.status==='Running'?'secondary':'outline'}>{h.status}</Badge>}
          </div>
          <p className="mt-1 text-xs text-muted-foreground"><span className="font-mono">{h.id}</span> · {h.zone}</p>
        </div>
        <span className="font-mono text-xs">{h.ip || 'No private IP'}</span>
        {binding && (reason ? <Badge variant="outline">{reason}</Badge> :
          <AddServer key={h.id+'/'+h.ip} projectId={binding.id} name={binding.name} candidate={h} state={live}/>)}
        {!binding && !data.inventoryOnly && !data.singleOnly && data.hosts?.some(target=>target.id===h.id) && !data.projects?.some(p=>p.existing===h.id) &&
          <Link className="underline" to={'/aliyun?existing='+encodeURIComponent(h.id)}>Use existing ECS</Link>}
      </div>)}
      {!rows.length && <p>{filter ? 'No matching ECS instances.' : 'No ECS instances reported in this region.'}</p>}
    </CardContent>}
  </Card>
}
