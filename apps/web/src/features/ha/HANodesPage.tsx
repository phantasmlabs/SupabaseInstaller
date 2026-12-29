import { ClusterHealth, healthBlocked } from './ClusterHealth'
import { memberLabel, StarterStatus } from './StarterRoles'
import { useQuery } from '@tanstack/react-query'
import { RefreshCw, Server, ShieldCheck } from 'lucide-react'
import { useEffect, useState, type FormEvent } from 'react'
import { apiFetch } from '@/api/client'
import { Link, useSearchParams } from 'react-router-dom'
import { AddServer, ServerProgress, useProjectServers, WorkerActions } from './AddServer'
import { SSHDeploy } from './SSHDeploy'
import { CloudInventory, BoundProject } from './ServerInventory'
import { useClusterEdition, sessionQueryOptions } from '@/api/session'
import type { HostResources } from '@/api/types'
import { NotFoundPage } from '@/app/router'
import { AsyncState } from '@/components/app/AsyncState'
import { PageHeader } from '@/components/app/PageHeader'
import { Badge } from '@/components/ui/badge'
import { Button, buttonVariants } from '@/components/ui/button'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Input } from '@/components/ui/input'
import { HANavigation } from './HANavigation'
import type { Inventory } from './types'

type Node = Omit<Inventory['nodes'][number], 'capabilityVersion'> & { address: string }
type Invitation = { nodeId: string; generation: number; expiresAt: string; token: string }
const hint = 'text-sm text-muted-foreground'
const validId = /^[a-z0-9][a-z0-9_-]{0,62}$/
const interval = 30_000

async function readNodes(signal: AbortSignal) {
  const { nodes } = await apiFetch<{ nodes: Node[] }>('/api/nodes', { signal })
  if (!Array.isArray(nodes) || new Set(nodes.map(n => n.id)).size !== nodes.length ||
    nodes.some(n => !validId.test(n.id) || n.id === 'local' || !Number.isSafeInteger(n.generation) || n.generation <= 0 ||
      typeof n.online !== 'boolean' || !Array.isArray(n.capabilities))) throw new Error('Unexpected node inventory.')
  return nodes
}

async function readResources(node: Node, signal: AbortSignal) {
  const data = await apiFetch<HostResources>('/api/nodes/' + encodeURIComponent(node.id) + '/resources?generation=' + node.generation, { signal })
  if (!(Number.isFinite(data.cpuPercent) && data.cpuPercent >= 0 && data.cpuPercent <= 100 &&
    Number.isInteger(data.cpuCores) && data.cpuCores > 0 && Number.isFinite(Date.parse(data.collectedAt))) ||
    [[data.memoryUsedBytes, data.memoryTotalBytes], [data.diskUsedBytes, data.diskTotalBytes]].some(([used, total]) =>
      !Number.isFinite(used) || !Number.isFinite(total) || used < 0 || total <= 0 || used > total)) {
    throw new Error('Invalid resource sample.')
  }
  return data
}

function NodeStatus({ node }: { node: Node }) {
  const online = node.state === 'active' && node.online
  const enabled = online && node.capabilities.includes('host.resources')
  const sample = useQuery({
    queryKey: ['ha-nodes', 'resources', node.id, node.generation],
    queryFn: ({ signal }) => readResources(node, signal), enabled, retry: false, gcTime: 0, refetchInterval: interval,
  })
  const data = sample.isSuccess ? sample.data : undefined
  const free = (used: number, total: number) => ((total - used) / 2 ** 30).toFixed(1) + ' GiB free'
  return <Card>
    <CardHeader>
      <CardTitle className="flex flex-wrap items-center justify-between gap-2">
        {node.id}<Badge variant={online ? 'secondary' : 'outline'}>{online ? 'Online' : node.state === 'active' ? 'Offline' : node.state}</Badge>
      </CardTitle>
      <p className={hint}>{node.failureDomain} · Generation {node.generation} · {node.address}</p>
      {node.lastSeen && <p className={hint}>Last heartbeat {new Date(node.lastSeen).toLocaleString()}</p>}
    </CardHeader>
    <CardContent className="space-y-2">
      {!enabled ? <p className={hint}>No live resource feed</p> :
        sample.isPending ? <p role="status">Reading resources…</p> :
          !data ? <p role="alert">Resources unavailable</p> : <>
            <dl className="grid grid-cols-[auto_1fr] gap-2 text-sm tabular-nums">
              <dt>CPU</dt><dd>{Math.round(data.cpuPercent)}% of {data.cpuCores} cores</dd>
              <dt>Memory</dt><dd>{free(data.memoryUsedBytes, data.memoryTotalBytes)}</dd>
              <dt>Disk</dt><dd>{free(data.diskUsedBytes, data.diskTotalBytes)}</dd>
            </dl>
            <p className={hint}>Sampled {new Date(data.collectedAt).toLocaleString()}</p>
          </>}
      {enabled && <Button size="sm" variant="outline" disabled={sample.isFetching} onClick={() => void sample.refetch()}>
        Refresh {node.id} resources
      </Button>}
    </CardContent>
  </Card>
}

function InviteNode({ refresh, close }: { refresh: () => void; close: () => void }) {
  const [pending, setPending] = useState(false)
  const [failed, setFailed] = useState(false)
  const [invitation, setInvitation] = useState<Invitation>()
  useEffect(() => {
    if (!invitation) return
    const timer = window.setTimeout(() => setInvitation(undefined), Date.parse(invitation.expiresAt) - Date.now())
    return () => window.clearTimeout(timer)
  }, [invitation])

  async function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (pending || invitation) return
    const fields = new FormData(event.currentTarget)
    const body = Object.fromEntries(fields.entries())
    setPending(true)
    setFailed(false)
    try {
      const receipt = await apiFetch<Invitation>('/api/nodes/invitations', { method: 'POST', body: JSON.stringify(body) })
      const [id, generation, random, ...other] = receipt.token.split('.')
      if (id !== body.id || receipt.nodeId !== id || !Number.isSafeInteger(receipt.generation) || receipt.generation < 1 ||
        generation !== String(receipt.generation) || other.length > 0 || !/^[A-Za-z0-9_-]{43}$/.test(random) ||
        !(Date.parse(receipt.expiresAt) > Date.now())) throw new Error('Invalid receipt')
      setInvitation(receipt)
    } catch { setFailed(true) }
    finally { setPending(false); refresh() }
  }
  return <Card>
    <CardHeader><CardTitle>Register a node</CardTitle>
      <p className={hint}>Use the identity printed by the node installer during prepare. Check the fingerprint on the target host.</p>
    </CardHeader>
    <CardContent>
      {invitation ? <div className="space-y-3">
        <p>Pass this one-time token to the join command on <strong>{invitation.nodeId}</strong> using standard input.
          It expires at {new Date(invitation.expiresAt).toLocaleTimeString()}.</p>
        <Input readOnly value={invitation.token} aria-label="One-time invitation" onFocus={e => e.currentTarget.select()} />
        <Button onClick={() => setInvitation(undefined)}>Dismiss token</Button>
      </div> : <form autoComplete="off" onSubmit={submit}>
        <fieldset disabled={pending} className="grid gap-3 text-sm md:grid-cols-2">
          <label>Node ID<Input name="id" required pattern="[a-z0-9][a-z0-9_\-]{0,62}" placeholder="node-a" /></label>
          <label>Failure domain<Input name="failureDomain" required pattern="[a-z0-9][a-z0-9_\-]{0,62}" placeholder="zone-a" /></label>
          <label>Private address and port<Input name="address" required placeholder="10.0.0.11:9443" /></label>
          <label>SHA-256 fingerprint<Input name="fingerprint" required pattern="[0-9a-f]{64}" /></label>
          <Button className="justify-self-start" type="submit">{pending ? 'Inviting…' : 'Create invitation'}</Button>
          <Button className="justify-self-start" variant="outline" type="button" onClick={close}>Close registration</Button>
        </fieldset>
        {failed && <p role="alert">Invitation unconfirmed. Review the node list and identity before trying again.</p>}
      </form>}
    </CardContent>
  </Card>
}

export function HANodesPage() {
  const enabled = useClusterEdition()
  const session = useQuery({ ...sessionQueryOptions(), enabled: false }).data
  const [params, setParams] = useSearchParams()
  const adding = params.get('add') === 'ssh'
  function setAdding(open: boolean) {
    const next = new URLSearchParams(params)
    if (open) next.set('add', 'ssh')
    else next.delete('add')
    setParams(next, { replace: true })
  }
  const binding = session?.projectServers && !session.mustChangePassword ? session.k3sSocial : undefined
  const live = useProjectServers(binding?.id,binding?.cluster)
  const fleet = !!(binding || session?.sshDeploy || session?.aliyun)
  const [show, setShow] = useState(false)
  const list = useQuery({ queryKey: ['ha-nodes', 'list'], queryFn: ({ signal }) => readNodes(signal),
    enabled, retry: false, gcTime: 0, refetchInterval: interval })
  if (!enabled && !fleet) return <NotFoundPage />
  return <main className="page min-w-0 space-y-5 [overflow-wrap:anywhere]" data-density="dashboard">
    {enabled && <HANavigation />}
    <PageHeader className={fleet ? 'flex-wrap [&_[data-slot=page-header-actions]]:max-w-full [&_[data-slot=page-header-actions]]:flex-wrap' : undefined} title={fleet ? "Servers" : "Nodes"} eyebrow="Cluster inventory" description={binding ? "Join an existing server to this project or drain a worker before retiring it." : enabled ? "Heartbeat and resource samples refresh every 30 seconds." : "Review deployments and manage connected servers."}
      actions={<>
        {session?.aliyun && <Link className={buttonVariants({variant:"outline"})} to="/aliyun">Alibaba Cloud</Link>}
        {enabled && <Button variant="outline" disabled={list.isFetching || live.isFetching} onClick={() => { void list.refetch(); if(binding) void live.refetch() }}><RefreshCw />Refresh nodes</Button>}
        {session?.sshDeploy && !adding && !session.mustChangePassword && <Button onClick={()=>setAdding(true)}>Deploy via SSH</Button>}
        {enabled && !show && <Button onClick={() => setShow(true)}>Invite node</Button>}
      </>} />
    {fleet && session?.mustChangePassword && <p role="alert"><Link to="/settings" className="underline">Change your password</Link> to manage deployments.</p>}
    {binding && <Card>
      <CardHeader><CardTitle className="flex flex-wrap items-center justify-between gap-2">
        <Link className="hover:underline" to={'/projects/'+encodeURIComponent(binding.id)+'/overview'}>{binding.name} · Cluster servers</Link>
        <div className="flex items-center gap-2">{live.isSuccess && <Badge variant="outline">{live.data.nodes.filter(n=>n.ready).length} / {live.data.nodes.length} ready</Badge>}<AddServer projectId={binding.id} name={binding.name} state={live}/></div>
      </CardTitle></CardHeader>
      <CardContent className="divide-y text-sm">
        <StarterStatus starter={live.data?.starter} blocked={live.isError || healthBlocked(live.data)}/>
        <ClusterHealth data={live.isSuccess ? live.data : undefined}/>
        <ServerProgress state={live}/>
        {live.isLoading && <p>Loading cluster servers…</p>}
        {live.isError && <p role="alert">Cluster inventory unavailable. <Button variant="outline" onClick={()=>live.refetch()}>Retry</Button></p>}
        {live.data?.nodes.map(n=><div key={[n.uid,n.name,n.ip].join("/")} className="py-3">
          {n.uid && !n.control && (!n.role || n.role === 'worker') && ((n.ready ? n.drainable : n.removable) || (live.data?.phase==='failed' && n.uid===live.data.resumeUID)) ? <WorkerActions projectId={binding.id} state={live} node={n}/> :
            <div className="flex items-center gap-3 px-3">
              {n.control ? <ShieldCheck className="size-4 text-primary" /> : <Server className="size-4 text-muted-foreground" />}
              <div className="min-w-0 flex-1"><strong className="font-medium">{n.name}</strong>
                <p className="mt-1 text-xs text-muted-foreground">{memberLabel(n)} · <span className="font-mono">{n.ip}</span></p>
              </div>
              <Badge variant={n.ready?'secondary':'destructive'}>{n.ready ? 'Ready' : 'Offline'}</Badge>
            </div>}
        </div>)}
      </CardContent>
    </Card>}
    {session?.sshDeploy && !session.mustChangePassword && <SSHDeploy cloud={!!session.aliyun} adding={adding} close={()=>setAdding(false)} />}
    {fleet && !session?.mustChangePassword && session?.k3sSocial && <BoundProject binding={session.k3sSocial} />}
    {session?.aliyun && !session.mustChangePassword && <CloudInventory binding={binding} live={live} />}
    {show && <InviteNode close={() => setShow(false)} refresh={() => void list.refetch()} />}
    {list.isLoading && <AsyncState variant="loading" />}
    {list.isError && <AsyncState variant="error" title="Node inventory unavailable" description="Check the Manager connection." onRetry={() => void list.refetch()} />}
    {list.isSuccess && (list.data.length ? <section className="grid gap-4 md:grid-cols-2 xl:grid-cols-3" aria-label="Node resources">
      {list.data.map(node => <NodeStatus key={node.id + ':' + node.generation} node={node} />)}
    </section> : binding ? null : <p>No registered nodes yet.</p>)}
  </main>
}
