import { useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { apiFetch } from '@/api/client'
import { Input } from '@/components/ui/input'
import { Button } from '@/components/ui/button'

const guidance: Record<string,string> = {
  sample:'Refresh the cluster sample and check the controller clock.',
  verification:'Verify the project binding and database identity before retrying.',
  quorum:'Check registered etcd voters and network reachability.',
  gateway:'Verify the private gateway and the external probe receipt.',
  controller:'Check controller ownership and the most recent renewal. Do not force election.',
  replication:'Check synchronous TLS streams and standby replay.',
  inventory:'Refresh the node inventory and verify Pod and EndpointSlice ownership.',
  connections:'Check direct connections and pool queues before adding replicas.',
  wal:'Inspect replication slots and replay progress before resuming growth.',
  disk:'Inspect the Manager host disk and archive retention. Preserve recovery points.',
  certificate:'Verify the public certificate chain and renew the gateway certificate.',
  latency:'Inspect REST request times and slow database queries.',
  queue:'Check Storage listener backlog and available workers.',
  realtime:'Check active Realtime sessions against connection capacity.',
  errors:'Inspect gateway failures and upstream readiness.',
  replicas:'Check pending Pods, image availability and readiness probes.',
  backup:'Check the failed backup or object verification receipt.',
  expired:'No verified recovery point in the last 24 hours. Check the backup schedule.',
  drill:'Review the isolated restore report and recovery objectives.',
  metrics:'Check the metrics adapter and HPA conditions before changing capacity.',
}

export function ClusterAlerts({codes}:{codes?:string[]}) {
  if(!codes?.length)return null
  return <ul role="alert" className="space-y-2 rounded-md border border-destructive/30 bg-destructive/5 p-3 text-xs">
    {codes.map(code=><li key={code}><strong className="capitalize text-destructive">{code}</strong> · {guidance[code] ?? 'Review the latest verified sample.'}</li>)}
  </ul>
}

export type LiveOperations = {
  used:number; usable:number; peak?:number; overBudget:boolean; lagBytes:number|null; diskFree:number; certificateDays?:number
  signals:Record<string,number>
  workloads:{name:string;desired:number;pods:{node:string;pod:string;ready:boolean;services:string[]
    containers:{name:string;ready:boolean;digest:string;restarts:number}[]}[]}[]
}

const signals = {restRps:'REST req/s',restLatencyMs:'REST latency (ms)',functionsActive:'Active functions',
  storageQueue:'Storage queue',realtimeConnections:'Realtime connections',gatewayErrors:'Gateway errors (%)'}

export function LiveResources({value:x}:{value:LiveOperations}) {
  const nodes = [...new Set(x.workloads.flatMap(d=>d.pods.map(p=>p.node)))].sort()
  const readings = [
    ['Database connections',x.used+' / '+x.usable],['Peak demand',x.overBudget?'Over budget':x.peak],
    ['WAL replay gap',x.lagBytes==null?'Unknown':x.lagBytes.toLocaleString()+' B'],
    ['Manager disk free',x.diskFree+'%'],['Certificate lifetime',x.certificateDays==null?'Unknown':x.certificateDays+' days'],
    ...Object.entries(signals).map(([key,label])=>[label,x.signals?.[key]??'Unknown']),
  ]
  return <div className="border-t border-border p-4">
    <dl className="grid gap-3 sm:grid-cols-3 lg:grid-cols-4">{readings.map(([k,v])=><div key={k}>
      <dt className="text-muted-foreground">{k}</dt><dd className="mt-1 font-medium tabular-nums">{v}</dd>
    </div>)}</dl>
    <details className="mt-4 border-t border-border pt-3">
      <summary className="cursor-pointer font-medium">Live workloads · {x.workloads.length} deployments</summary>
      <div className="my-3 flex flex-wrap gap-2">{x.workloads.map(d=>{
        const ready=d.pods.filter(p=>p.ready).length
        return <span className={'rounded border px-2 py-1 '+(ready<d.desired?'text-destructive':'')} key={d.name}>{d.name} · {ready}/{d.desired} ready</span>
      })}</div>
      {nodes.map(node=><details className="border-t border-border py-2" key={node}>
        <summary className="cursor-pointer">{node||'Pending scheduling'}</summary>
        {x.workloads.flatMap(d=>d.pods).filter(p=>p.node===node).map(p=><div key={p.pod} className="mt-3 border-l pl-3 [overflow-wrap:anywhere]">
          <strong>{p.pod}</strong> · {p.ready?'Ready':'Waiting'}
          <p className="text-muted-foreground">Ready service endpoints · {p.services.join(', ')||'None'}</p>
          {p.containers.map(c=><p key={c.name} className="mt-1">{c.name} · {c.ready?'Ready':'Waiting'} · {c.restarts} restarts <code className="block select-all text-muted-foreground">{c.digest||'Image digest unknown'}</code></p>)}
        </div>)}
      </details>)}
    </details>
  </div>
}

type Event = {id:string;actor:string;action:string;at:number;outcome:string;details?:string}
export function ClusterAudit({projectId,readOnly}:{projectId:string;readOnly?:boolean}) {
  const [password,setPassword]=useState('')
  const [busy,setBusy]=useState(false)
  const [result,setResult]=useState('')
  async function revoke(){
    if(!password || busy)return
    setBusy(true)
    try{
      await apiFetch('/api/projects/'+encodeURIComponent(projectId)+'/revoke-other-sessions',{method:'POST',body:JSON.stringify({password})})
      setResult('All other administrator sessions signed out.')
    }catch{setResult('Sign-out not confirmed. Check your password and session.')}
    finally{setBusy(false);setPassword('');void history.refetch()}
  }
  const [open,setOpen]=useState(false)
  const url='/api/projects/'+encodeURIComponent(projectId)+'/audit'
  const history=useQuery({queryKey:['cluster-audit',projectId],enabled:open,retry:false,gcTime:0,
    queryFn:({signal})=>apiFetch<Event[]>(url,{signal})})
  return <details className="rounded-lg border border-border p-3 text-xs" onToggle={e=>{setOpen(e.currentTarget.open);setPassword('')}}>
    <summary className="cursor-pointer font-medium">Operations &amp; alert history</summary>
    {open&&<><div className="my-3 flex items-center gap-3">
      <Button size="sm" variant="outline" disabled={history.isFetching} onClick={()=>history.refetch()}>Refresh history</Button>
      <a href={url+'?download=1'} download className="underline">Export latest 500 events</a>
    </div>
    {!readOnly && <details className="mb-3" onToggle={()=>setPassword('')}>
      <summary className="cursor-pointer">Session security</summary>
      <div className="mt-2 flex flex-wrap items-end gap-2">
        <label>Current password<Input type="password" autoComplete="current-password" value={password} onChange={e=>setPassword(e.target.value)}/></label>
        <Button size="sm" variant="outline" disabled={!password||busy} onClick={revoke}>Sign out other sessions</Button>
      </div>{result&&<p role="status">{result}</p>}
    </details>}
    {history.isError?<p role="alert">Audit history unavailable.</p>:history.isLoading?'Loading history…':!history.data?.length?'No events recorded.':
      <ol className="max-h-80 overflow-auto">{history.data.map(e=><li key={e.id} className="border-t py-2 [overflow-wrap:anywhere]">
        <strong>{e.action}</strong> · {e.outcome} · {new Date(e.at*1000).toLocaleString()}
        <p className="text-muted-foreground">Actor {e.actor} · Operation {e.id}</p>{e.details&&<p>{e.details}</p>}
      </li>)}</ol>}</>}
  </details>
}
