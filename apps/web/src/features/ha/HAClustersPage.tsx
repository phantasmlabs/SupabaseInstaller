import { ClusterAudit } from './ClusterOperations'
import { ClusterHealth, healthBlocked } from './ClusterHealth'
import { Capabilities } from '../projects/Capabilities'
import { ElasticHASetup, setupRoles } from './ElasticHASetup'
import { StandardEntry } from './StandardEntry'
import { memberLabel, StarterStatus } from './StarterRoles'
import './ClusterControls.css'
import { ClusterActions } from './ClusterActions'
import { ServerProgress, WorkerActions, useProjectServers } from './AddServer'
import { NodeTopology, SnapshotTopology } from './NodeTopology'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { RefreshCw } from 'lucide-react'
import { Navigate, Link, useParams, useSearchParams } from 'react-router-dom'
import { apiFetch } from '@/api/client'
import { sessionQueryOptions, useClusterEdition, useHAPreflight } from '@/api/session'
import { NotFoundPage } from '@/app/router'
import { AsyncState } from '@/components/app/AsyncState'
import { PageHeader } from '@/components/app/PageHeader'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { ClusterWorkspace, Facts, MetricStrip } from './ClusterWorkspace'
import { ClusterOverview } from './ClusterOverview'
import { OverviewServices } from '../project/OverviewSummary'
import { useRecoveryList, RecoveredClusters } from './RecoveredClusters'
import { PersistentAllocations } from './Allocations'
import { HANavigation } from './HANavigation'
import { ComputePanel, useComputePolicy, workloadKey } from "./ComputePanel"
import { ElasticPanel, useElasticSnapshot } from './ElasticPanel'
import { StagedConfigurations } from './StagedConfigurations'
import type { HAAllocation, HAServer, Inventory } from './types'
import { matchesInputs } from './useDCS'
import { matchesPrimary } from './usePrimaries'
import { useReservations, type Reservations } from './useReservations'
import { matchesServer } from './useServerFiles'
import { matchesAllocation } from './useServers'
import { matchesSwitch } from './useSwitches'
import { matchesStandby } from './useStandbys'
import { matchesApp, matchesGateway, matchesSnapshot, matchesWriter } from './useWriters'

const hint = 'text-sm text-muted-foreground'
type Servers = Reservations['allocations']['servers']

// Only display records linked to the same allocation, manifest and database run.
// A recorded startup receipt does not establish present ownership of the writer.
function deploymentRecords(server: HAServer, servers: Servers) {
  const { standbys } = servers
  const { writers, apps, gateways } = standbys
  const workspace = servers.workspaces.list.isSuccess && servers.workspaces.list.data?.find(w => matchesServer(w, server) && !('expiresAt' in w))
  const trust = servers.trust.list.isSuccess && servers.trust.list.data?.find(t => matchesServer(t, server) && 'expiresAt' in t)
  const run = workspace && !('expiresAt' in workspace) && trust && 'expiresAt' in trust && servers.dcs.list.isSuccess &&
    servers.dcs.list.data?.find(r => matchesInputs(r, { server, workspace, trust }))
  const seed = servers.seeds.list.isSuccess && servers.seeds.list.data?.find(s => s.serverId === server.id)
  const primary = run && seed && servers.primaries.list.isSuccess &&
    servers.primaries.list.data?.find(p => matchesPrimary(p, run, seed))
  const records = run && primary && apps.list.isSuccess && apps.list.data?.filter(a => matchesApp(a, primary, run, server))
  return { standbys, writers, apps, gateways, workspace, trust, run, seed, primary, records }
}

function nodeRecords(server: HAServer, servers: Servers) {
  const { standbys, writers, gateways, run, primary, records } = deploymentRecords(server, servers)
  if (!run || !primary) return
  const switches = standbys.switches.list
  const change = switches.data?.find(s => s.serverId === server.id)
  const leader = switches.isSuccess && switches.data && (!change || (matchesSwitch(change, primary) && change.state === 'active'))
    ? change?.leader ?? 'A' : undefined
  const dbNodes = new Map<string, string>()
  const workloads = new Map<string, {role:string; running:number; ready:number}[]>()
  for (const {seat, nodeId} of server.members) {
    const db = seat === 'A' ? primary : standbys.list.isSuccess &&
      standbys.list.data?.find(r => r.nodeId === nodeId && r.seat === seat && matchesStandby(r, primary, run))
    const services: {role:string; running:number; ready:number}[] = []
    const add = (role: string, count = 1) => {
      if (count > 0) services.push({ role, running: count, ready: count })
    }
    if (db && db.state === 'running') {
      add('postgres')
      dbNodes.set(seat, nodeId)
    }
    if (writers.list.isSuccess && writers.list.data?.some(w => w.seat === seat && w.state === 'running' && matchesWriter(w, primary, run, server))) add('writer')
    const app = records && records.find(a => a.seat === seat && a.state === 'running')
    if (app) {
      for (const key of ['rest', 'functions', 'auth', 'storage', 'supavisor'] as const) add(key, app[key] ?? 0)
    }
    if (records && gateways.list.isSuccess && gateways.list.data?.some(g => g.seat === seat && g.state === 'running' &&
      matchesGateway(g, primary, run, server) && matchesSnapshot(g, records))) add('gateway')
    if (services.length) workloads.set(nodeId, services)
  }
  const source = leader && dbNodes.get(leader)
  return { workloads, database: source ? {primary: source, replicas: [...dbNodes.values()].filter(n => n !== source)} : undefined }
}

function SeatProgress({ server, servers, inventory }: { server: HAServer; servers: Servers; inventory: Inventory }) {
  const { standbys, writers, apps, gateways, workspace, trust, run, seed, primary, records } = deploymentRecords(server, servers)
  const incomplete = [servers.workspaces, servers.trust, servers.dcs, servers.seeds, servers.primaries, standbys, writers, apps, gateways]
    .some(group => group.list.isError)

  return <>
    {incomplete && <p role="alert" className="text-sm text-destructive">Some receipts are unavailable. Refresh before changing this cluster.</p>}
    <Table aria-label={'Seat progress for ' + server.slug}>
      <TableHeader><TableRow>
        {['Seat', 'Node', 'Workspace', 'TLS', 'etcd', 'PostgreSQL', 'Writer proxy', 'Apps', 'Gateway'].map(h => <TableHead key={h}>{h}</TableHead>)}
      </TableRow></TableHeader>
      <TableBody>{server.members.map(({ seat, nodeId, generation }, i) => {
        const node = inventory.nodes.find(n => n.id === nodeId && n.generation === generation)
        const database = run && primary && (seat === 'A' ? primary : standbys.list.isSuccess &&
          standbys.list.data?.find(s => s.seat === seat && matchesStandby(s, primary, run)))
        const writer = run && primary && writers.list.isSuccess &&
          writers.list.data?.find(w => w.seat === seat && matchesWriter(w, primary, run, server))
        const app = records && records.find(a => a.seat === seat)
        const gateway = run && primary && records && gateways.list.isSuccess &&
          gateways.list.data?.find(g => g.seat === seat && matchesGateway(g, primary, run, server) && matchesSnapshot(g, records))
        return <TableRow key={seat}>
          <TableCell>{seat}</TableCell>
          <TableCell><strong>{nodeId}</strong><span className="block text-xs text-muted-foreground">
            {node ? node.failureDomain + ' · ' + (node.online ? 'Online' : 'Offline') : 'Check generation'}
          </span></TableCell>
          <TableCell>{workspace ? workspace.members[i].state : '—'}</TableCell>
          <TableCell>{trust && 'expiresAt' in trust ? Date.parse(trust.expiresAt) <= Date.now() ? 'Expired' : trust.members[i].state : '—'}</TableCell>
          <TableCell>{run ? run.members[i].state : '—'}</TableCell>
          <TableCell>{database ? database.state : '—'}</TableCell>
          <TableCell>{writer ? writer.state : '—'}</TableCell>
          <TableCell>{app ? app.state + ' · REST × ' + app.rest + ' · Functions × ' + app.functions : '—'}</TableCell>
          <TableCell>{gateway ? gateway.state : '—'}</TableCell>
        </TableRow>
      })}</TableBody>
    </Table>
  </>
}

function ClusterSummary({ allocation, servers, inventory }: { allocation: HAAllocation; servers: Servers; inventory: Inventory }) {
  const server = servers.list.isSuccess ? servers.list.data?.find(s => s.id === allocation.id) : undefined
  const valid = server && matchesAllocation(server, allocation)
  const id = allocation.id
  const state = !servers.list.isSuccess ? 'Identity unavailable' : !server ? 'Allocated' : !valid ? 'Identity mismatch' :
    servers.dataPurges?.[id] ? 'Deleting data' : servers.runtimeCleanups?.[id] ? 'Removing runtime' :
      servers.shutdowns?.[id] ? 'Stopping' : servers.holds?.[id] ? 'Maintenance' :
        server.state === 'retired' ? 'Retired' : 'Prepared'
  return <Card>
    <CardHeader>
      <CardTitle className="flex flex-wrap items-center gap-2">
        {valid ? server.slug : allocation.scope}<Badge variant="secondary">{state}</Badge>
        <a href={'#allocation-' + id} onClick={() => { const parent = document.getElementById('allocation-' + id)?.closest('details'); if (parent) parent.open = true }} className="ml-auto text-sm font-medium text-primary underline">Manage allocation</a>
      </CardTitle>
      <p className={hint}>{allocation.plan.ingress.httpHost} · {allocation.plan.replication === 'strict_sync' ? 'Strict synchronous' : 'Asynchronous'} replication</p>
    </CardHeader>
    {valid && server.state === 'prepared' && <CardContent><SeatProgress server={server} servers={servers} inventory={inventory} /></CardContent>}
  </Card>
}

export function ClusterProject({ projectId }: { projectId: string }) {
  if (projectId.startsWith('ha.recovery-')) return <RecoveryProject />
  if (/^ha\.[a-f0-9]{32}$/.test(projectId)) return <HAClustersPage />
  if (/^ha\.(k3s-|monitor-)/.test(projectId)) return <CapacityProject />
  return <NotFoundPage />
}

export function CapacityProject() {
  const session = useQuery({ ...sessionQueryOptions(), enabled: false }).data
  const [params] = useSearchParams()
  const { projectId } = useParams()
  const login = session?.k3sSocial
  const bound = login && login.id === projectId ? login : undefined
  const clusterEdition = useClusterEdition()
  const serverAccess = !!(clusterEdition && session?.projectServers && !session.mustChangePassword && bound)
  const servers = useProjectServers(serverAccess ? bound?.id : undefined, bound?.cluster)
  const live = serverAccess && servers.isSuccess ? servers.data : undefined
  // An expired sample may render while the current mount rechecks it.
  // Never mount mutation controls with that previous observation.
  const reviewing = !!live && servers.fetchStatus !== 'idle' && !servers.isFetchedAfterMount
  const commands = !!bound && clusterEdition && session?.projectCommands !== false
  const components = useQuery({
    queryKey: ['project-services', bound?.id, bound?.cluster], enabled: commands, retry: false,
    queryFn: () => apiFetch<{ services: Record<string, boolean> }>('/api/projects/' + bound?.id + '/services'),
  })
  const monitor = projectId?.startsWith('ha.monitor-') ? projectId.slice('ha.monitor-'.length).replace('.', '/') : undefined
  const target = monitor ?? (bound ? bound.namespace + '/' + bound.name : params.get('target'))
  const enabled = clusterEdition && !!target
  const snapshot = useElasticSnapshot(enabled && !!session?.elastic)
  const policy = useComputePolicy(enabled && !!session?.compute)
  if (!session || !enabled || (projectId && !bound && !monitor)) return <NotFoundPage />
  const saved = session.elastic && snapshot.data && workloadKey(snapshot.data) === target && (!bound || bound.cluster === snapshot.data.cluster) ? snapshot.data : undefined
  // The live project inventory owns membership. Retain older workload samples only for matching nodes.
  const starter = live?.starter
  const liveDB = starter?.primary && starter.standby ? {
    primary: starter.primary, replicas: [starter.standby],
    phase: starter.phase, failures: saved?.database?.failures ?? 0, pool: saved?.database?.pool ?? '',
    links: [{name:starter.standby, mode:starter.synchronous ? 'sync' : 'Unconfirmed', lag:null}],
  } : undefined
  const s = saved && live && saved.cluster === live.cluster && saved.runtime !== 'docker' ? {
    ...saved, database: liveDB ?? saved.database, nodes: live.nodes.map(node => {
      const previous = saved.nodes.find(n => n.name === node.name)
      return { ...previous, ...node, control: node.control ?? previous?.control ?? false,
        schedulable: node.schedulable ?? previous?.schedulable ?? false, workloads: node.workloads ?? previous?.workloads }
    }),
  } : saved
  const c = session.compute && policy.data && workloadKey(policy.data) === target ? policy.data : undefined
  if (!projectId && login && target === login.namespace + '/' + login.name && (!s || login.cluster === s.cluster)) return <Navigate replace to={'/projects/' + login.id + '/overview'} />
  if (!projectId && (s || c)) return <Navigate replace to={'/projects/ha.monitor-' + encodeURIComponent(target.replace('/', '.')) + '/overview'} />
  const workload = s ?? c ?? (bound && { namespace: bound.namespace, application: bound.name })
  const refresh = () => {
    if (commands) void components.refetch()
    if (serverAccess) void servers.refetch()
    if (session.elastic) void snapshot.refetch()
    if (session.compute) void policy.refetch()
  }
  if (!workload) return <main className="page">
    <Link to="/projects">← Projects</Link>
    {snapshot.isLoading || policy.isLoading ? <AsyncState variant="loading" /> :
      <AsyncState variant="error" title="Cluster unavailable" description="Check the connected workload and try again." onRetry={refresh} />}
  </main>
  const database = starter?.synchronous && starter.primary && starter.standby
    ? {primary:starter.primary, replicas:[starter.standby]} : undefined
  const topology = live && !s && <NodeTopology database={database} name={workload.application} nodes={live.nodes.map(n => ({
    ...n, detail: memberLabel(n) + ' · ' + n.ip,
    extra: n.schedulable == null ? 'Scheduling unknown' : n.schedulable ? 'Scheduling enabled' : 'Scheduling paused',
  }))} />
  const settings = c && <ComputePanel target={target} />
  const stale = s && (snapshot.isError || s.stale)
  return <ClusterWorkspace key={target} name={workload.application} origin={bound?.api}
    detail={<span className="cc-meta">
      <span title={s?.cluster || bound?.cluster}>Cluster · {workload.namespace}</span>
      {s && <time dateTime={new Date(s.at * 1000).toISOString()}>Updated {new Date(s.at * 1000).toLocaleTimeString()}</time>}
    </span>}
    actions={<div className="cluster-refresh">
      {bound && serverAccess && !reviewing
        ? <ClusterActions key={bound.id} projectId={bound.id} name={bound.name} cloud={session.aliyun}
            state={servers} refresh={refresh} refreshing={snapshot.isFetching || policy.isFetching || servers.isFetching} />
        : <Button className="cc-refresh" variant="outline" aria-label="Refresh" title="Refresh"
            disabled={snapshot.isFetching || policy.isFetching} onClick={refresh}><RefreshCw /></Button>}
    </div>}
    notice={<>
      {reviewing && <p role="status">Refreshing server inventory…</p>}
      {bound && !reviewing && live?.nodes.map(node => <WorkerActions key={[node.uid,node.name,node.ip].join("/")} projectId={bound.id} node={node} state={servers} />)}
      {serverAccess && servers.isError && <p role="alert">Live server inventory unavailable.</p>}
      {bound && <StarterStatus starter={starter} blocked={healthBlocked(live)}/>}
      {bound && !reviewing && <ServerProgress state={servers}/>}
      {stale && <p role="alert" className="cluster-alert">Historical snapshot · Refresh before making changes.</p>}
      {snapshot.isError && !s && <p role="alert">Cluster metrics unavailable.</p>}
      {policy.isError && <p role="alert">Scaling controller unavailable.</p>}
    </>}
    panels={{
      overview: <>
        {bound && !reviewing && live && (setupRoles(live).length > 0
          ? <ElasticHASetup key={bound.id} projectId={bound.id} state={servers} cloud={session.aliyun}/>
          : live.starter?.entry && <StandardEntry key={bound.id} projectId={bound.id} data={live} refresh={() => servers.refetch()} />)}
        {bound && <ClusterHealth data={live} application={commands ? undefined : bound.name}/>}
        {commands && components.isError && <p role="alert">Service inventory unavailable.</p>}
        {(!bound || commands) && <OverviewServices services={{ auth: bound ? true : undefined, database: s?.database ? true : undefined, ...components.data?.services,
          ...Object.fromEntries(s?.infrastructure?.filter(i => ['studio', 'meta'].includes(i.role)).map(i => [i.role === 'meta' ? 'postgresMeta' : 'studio', i.desired > 0]) ?? []),
          ...Object.fromEntries(s?.services.map(v => [v.role.toLowerCase(), v.desired > 0]) ?? []) }} />}
        {bound && serverAccess && !reviewing && <ClusterAudit readOnly={live?.readOnly} key={'audit-'+bound.id} projectId={bound.id}/>}
        <Capabilities mode="K" snapshot={saved} live={live} sampled={servers.dataUpdatedAt}
          disabled={!!bound && !serverAccess} stale={!!stale} error={(serverAccess && servers.error) || (session.elastic && snapshot.error)} />
        {topology}{s ? <ClusterOverview snapshot={s} historical={!!stale} /> : c && <Facts title="Scaling policy" rows={[
        ['Automatic scaling', c.paused ? 'Paused' : 'On'], ['Node range', c.minNodes + ' – ' + c.maxNodes],
        ['Managed workers', c.workers], ['Live metrics', 'No snapshot connected'],
      ]} />}
      </>,
      infrastructure: s ? <><SnapshotTopology snapshot={s} historical={!!stale} /><ElasticPanel /></> : <>{topology}{settings}</>,
      settings: <><Facts title="Project details" rows={[
        ['Namespace', workload.namespace], ['Application', workload.application], ['Cluster', s?.cluster ?? 'Not reported'],
      ]} />{settings}</>,
    }} />
}

export function RecoveryProject() {
  const { projectId, recoveryId = projectId?.slice('ha.recovery-'.length) } = useParams()
  const enabled = useHAPreflight()
  const list = useRecoveryList(enabled)
  if (!enabled || !recoveryId) return <NotFoundPage />
  if (!projectId) return <Navigate replace to={'/projects/ha.recovery-' + encodeURIComponent(recoveryId) + '/overview'} />
  const row = list.data?.recoveries.find(r => r.projectId === recoveryId)
  const registration = <RecoveredClusters projectId={recoveryId} key={recoveryId} />
  return <ClusterWorkspace name={recoveryId} detail="Cluster · Recovery controller" panels={{
    overview: row ? <Facts title="Recovery status" rows={[
      ['Status', list.isError ? 'Unknown' : row.state],
      ['Primary', row.primary || 'Unknown'], ['Standbys', row.standbys?.join(', ') || 'None reported'],
      ['Last report', row.observedAt ? new Date(row.observedAt).toLocaleString() : 'Unavailable'],
    ]} /> : registration,
    infrastructure: registration, settings: registration,
  }} />
}

export function HAClustersPage() {
  const { projectId, allocationId = projectId?.slice(3) } = useParams()
  const enabled = useHAPreflight()
  const client = useQueryClient()
  const reservations = useReservations(enabled, true)
  const { list, servers, busy } = reservations.allocations
  const inventory = useQuery({
    queryKey: ['ha-preflight', 'inventory'], queryFn: ({ signal }) => apiFetch<Inventory>('/api/ha/preflight', { signal }),
    enabled, retry: false, gcTime: 0, refetchOnWindowFocus: false, refetchOnReconnect: false,
  })
  const refresh = () => void client.invalidateQueries({ queryKey: ['ha-preflight'] })
  if (!enabled) return <NotFoundPage />
  if (allocationId && !projectId) return <Navigate replace to={'/projects/ha.' + allocationId + '/overview'} />
  const selected = list.data?.find(item => item.id === allocationId)
  if (allocationId && list.isSuccess && !selected) return <NotFoundPage />
  if (allocationId) {
    if (list.isPending) return <main className="page"><AsyncState variant="loading" /></main>
    if (!selected || list.isError) return <main className="page"><AsyncState variant="error" title="Project unavailable" onRetry={refresh} /></main>
    const identity = servers.list.data?.find(s => s.id === allocationId)
    const server = servers.list.isSuccess && identity && matchesAllocation(identity, selected) ? identity : undefined
    const prepared = server?.state === 'prepared'
    const held = !!servers.holds?.[allocationId]
    const state = !servers.list.isSuccess ? 'Unknown' : identity && !server ? 'Identity mismatch' :
      held ? 'Maintenance' : prepared ? 'Prepared' : server ? 'Retired' : 'Allocated'
    const plan = selected.plan
    const reported = server && prepared ? nodeRecords(server, servers) : undefined
    const nodes = plan.members.map((m, index) => {
      const node = inventory.isSuccess && inventory.data.nodes.find(n => n.id === m.nodeId && n.generation === m.generation)
      const planned = plan.services.filter(service => service.replicas[index] > 0).map(service => service.name + ' × ' + service.replicas[index])
      return { name: m.nodeId, workloads: reported?.workloads.get(m.nodeId), extra: 'Planned · ' + (planned.join(', ') || 'No app replicas'), ready: node ? node.online : undefined, detail: node ? node.failureDomain : 'Awaiting verification' }
    })
    const details = <Facts title="Project details" rows={[
      ['Deployment', state], ['API host', plan.ingress.httpHost],
      ['Replication', plan.replication === 'strict_sync' ? 'Strict synchronous' : 'Asynchronous'],
    ]} />
    return <ClusterWorkspace key={allocationId} name={server?.slug ?? selected.scope} detail={'Cluster · ' + plan.ingress.httpHost}
      actions={<Button variant="outline" disabled={busy || inventory.isFetching || list.isFetching || servers.list.isFetching} onClick={refresh}><RefreshCw />Refresh</Button>}
      notice={<>
        {inventory.isError && <p className="cluster-alert" role="alert">Node status unavailable. Refresh to retry.</p>}
        {inventory.isSuccess && nodes.some(n => !n.ready) && <p className="cluster-alert" role="alert">
          Check node connectivity · {nodes.filter(n => !n.ready).map(n => n.name).join(', ')}
          <Link to="/ha/nodes">Inspect servers →</Link>
        </p>}
        {(!prepared || held) && <p className="cluster-alert" role="status">{state} · Check infrastructure before managing services.</p>}
      </>}
      panels={{
        overview: <>
          <MetricStrip items={[
            ['Deployment', state, 'Manager record'],
            ['Nodes online', nodes.some(n => n.ready == null) ? '—' : nodes.filter(n => n.ready).length + ' / ' + nodes.length, 'Agent heartbeat'],
            ['Services', plan.services.length, 'In deployment plan'],
            ['Replication', plan.replication === 'strict_sync' ? 'Sync' : 'Async', 'PostgreSQL'],
          ]} />
          <NodeTopology name={server?.slug ?? selected.scope} nodes={nodes} database={reported?.database} heartbeat />
          <OverviewServices services={{ database: true, ...Object.fromEntries(plan.services.map(v => [v.name === 'postgrest' ? 'rest' : v.name, v.replicas.some(n => n > 0)])) }} />
          <details className="cluster-block">
            <summary>Planned replicas by service</summary>
            <div className="cluster-plan">{plan.services.map(service => <div key={service.name}>
              {service.name}<strong>{service.replicas.reduce((a,b) => a + b, 0)}</strong>
            </div>)}</div>
          </details>
        </>,
        settings: details,
        infrastructure: inventory.isSuccess && <>
          <NodeTopology name={server?.slug ?? selected.scope} nodes={nodes} database={reported?.database} heartbeat />
          <details className="cluster-block"><summary>Deployment details</summary>
            <ClusterSummary allocation={selected} servers={servers} inventory={inventory.data} />
          </details>
          <details className="cluster-block">
            <summary>Maintenance and deployment controls</summary>
            <PersistentAllocations allocationId={allocationId} reservations={reservations} />
          </details>
        </>,
      }} />
  }
  return <main className="page min-w-0 space-y-5 [overflow-wrap:anywhere]" data-density="dashboard">
    <HANavigation />
    <PageHeader title="Cluster operations" eyebrow="Experimental HA" className="flex-wrap [&>[data-slot=page-header-actions]]:flex-wrap"
      description="Review Manager receipts by seat. A dash means no matching record. Verify current health before changing traffic."
      actions={<>
        <Button variant="outline" disabled={busy || inventory.isFetching || list.isFetching || servers.list.isFetching} onClick={refresh}>
          <RefreshCw />Refresh clusters
        </Button>
      </>} />
    <ElasticPanel /><RecoveredClusters />
    {inventory.isPending ? <AsyncState variant="loading" /> : inventory.isError ?
      <AsyncState variant="error" title="Cluster inventory unavailable" description="Refresh to review current Agent settings." onRetry={refresh} /> : <>
        {list.isSuccess && list.data.map(item => <ClusterSummary key={item.id} allocation={item} servers={servers} inventory={inventory.data} />)}
        {!!reservations.stages.active.length && <StagedConfigurations reservations={reservations} />}
        <PersistentAllocations reservations={reservations} />
      </>}
  </main>
}
