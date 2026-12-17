import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter } from 'react-router-dom'
import { setCSRFToken } from '@/api/client'
import { ProjectsPage } from '../projects/ProjectsPage'
import { PreflightPage } from './PreflightPage'
import { HAClustersPage } from './HAClustersPage'
import type { HAGateway, HAApp, HAWriter, HASwitch, HAStandby, HAPrimary, HASeed, HADCS, HAAllocation, HAReservation, HAServer, HAStage, HATrust, HAWorkspace, Inventory, Report, ReservationVerification } from './types'

export const path = '/api/ha/preflight'
export const json = (value: unknown, status = 200) => new Response(JSON.stringify(value), { status })
export const inventory: Inventory = {
  nodes: ['a', 'b', 'c'].map((id, i) => ({
    id: 'node-' + id, generation: i + 4, state: 'active', online: true, failureDomain: 'zone-' + id,
    lastSeen: '2026-12-13T00:00:00Z', capabilityVersion: 2, capabilities: ['host.resources', 'host.ports', 'projects.runtime'],
  })),
  sources: [{ id: 'bee', slug: 'bee-db', revision: 3 }], minPort: 8000, maxPort: 8999,
  example: {
    mode: 'ha', replication: 'strict_sync', allowWritePause: false, requireZeroLoss: false, storage: 'shared',
    sourceProjectId: '', recoveryPointId: '',
    members: Array.from({ length: 3 }, () => ({ nodeId: '', generation: 0, http: true, sql: true, writer: true })),
    ingress: { httpHost: '', sqlHost: '', writerHost: '', httpPort: 8000, sessionPort: 8001, transactionPort: 8002,
      writerPort: 8003, tls: 'external', applications: 'writer', management: 'writer', session: 'writer', transaction: 'writer', direct: 'disabled' },
    services: ['gateway', 'postgrest', 'auth', 'storage', 'functions', 'supavisor'].map(name => ({
      name, replicas: [1, 1, 1], minimumReady: 2, surge: 1, path: name === 'gateway' ? 'none' : 'direct', pool: name === 'gateway' ? 0 : 20,
    })),
    budget: { maxConnections: 250, poolerInternal: 5, poolerClients: 100, externalClients: 100, realtime: 5, otherDirect: 10,
      directClients: 0, reconnect: 15, operations: 10, freeCores: 2, freeMemoryGiB: 4, freeDiskGiB: 50 },
  },
}
export const report: Report = {
  deploymentAllowed: false, checkedAt: '2026-12-13T00:00:01Z',
  issues: [{ code: 'budget', message: 'Revise the PostgreSQL budget.' }],
  releaseBlockers: [{ code: 'trial', message: 'Verify recovery on independent hosts.' }],
  members: [{ ...inventory.nodes[0], agentSha256: 'e'.repeat(64), freePorts: [8001, 8002], usable: true }],
  connections: { limit: 100, steady: 80, overlap: 20, reconnect: 5, operations: 10, headroom: -15, poolClients: 125, poolCapacity: 200 },
  services: [{ name: 'postgrest', planned: 3, usable: 3, minimumReady: 2, surge: 1, backend: 55, poolClients: 0, oneLossMargin: 0 }],
  domainLoss: [{ domain: 'zone-a', survivingMembers: 2, http: 1, sql: 1, writer: 2, poolMargin: -25, serviceMargins: { postgrest: -1 } }],
  recovery: { backupId: 'local-3', createdAt: '2026-12-12T23:57:10Z', revision: 3, postgresVersion: 170006, imageId: 'sha256:' + 'd'.repeat(64), templateSha256: 'f'.repeat(64) },
}

export function mount(fetcher: typeof fetch, enabled?: boolean, projects = false, clusters = false) {
  vi.stubGlobal('fetch', fetcher)
  vi.stubGlobal('PointerEvent', MouseEvent)
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, gcTime: 0 } } })
  client.setQueryData(['session'], { username: 'admin', haPreflight: enabled })
  setCSRFToken('csrf')
  return render(<QueryClientProvider client={client}><MemoryRouter>{projects ? <ProjectsPage /> : clusters ? <HAClustersPage /> : <PreflightPage />}</MemoryRouter></QueryClientProvider>)
}

afterEach(() => {
  vi.unstubAllGlobals()
  setCSRFToken('')
})

export const stagesPath = '/api/ha/stages'
export const reservationsPath = '/api/ha/reservations'
export const serversPath = '/api/ha/servers'
export const trustPath = '/api/ha/trust'
export const workspacesPath = '/api/ha/workspaces'
export const allocationsPath = '/api/ha/allocations'
export const stageId = 'b'.repeat(32)
export const reservationId = 'a'.repeat(32)
export const verifyPath = reservationsPath + '/' + reservationId + '/verify'
export const missing = { code: 'recovery_missing', message: 'Choose a recovery point for migration.' }
export function reservation(migration = false): HAReservation {
  return {
    id: reservationId, createdAt: new Date().toISOString(), expiresAt: new Date(Date.now() + 900_000).toISOString(),
    plan: {
      ...inventory.example, allowWritePause: true,
      members: inventory.nodes.map((n, i) => ({ nodeId: n.id, generation: n.generation, http: true, sql: i !== 2, writer: i !== 1 })),
      ingress: { ...inventory.example.ingress, httpHost: 'api.example.com', sqlHost: 'sql.example.com', writerHost: 'writer.internal' },
      sourceProjectId: migration ? 'bee' : '', recoveryPointId: migration ? 'local-3' : '',
    },
    report: {
      ...report, issues: migration ? [] : [missing], recovery: migration ? report.recovery : undefined,
      members: inventory.nodes.map(n => ({ ...n, usable: true, freePorts: [8000, 8001, 8002, 8003] })),
      connections: { ...report.connections, limit: 250, headroom: 135 },
    },
  }
}

export function verification(item: HAReservation): ReservationVerification {
  return {
    report: item.report, verified: true, databasePreview: { engine: 'postgres', isolated: true },
    members: item.plan.members.map((m, i) => ({
      nodeId: m.nodeId, seat: 'ABC'[i], verified: true, message: '',
      ports: { http: 8000, ...(m.sql ? { session: 8001, transaction: 8002 } : {}), ...(m.writer ? { writer: 8003 } : {}) },
      services: { gateway: 1, postgrest: 1, auth: 1, storage: 1, functions: 1, supavisor: 1 },
    })).reverse(),
  }
}

export function stage(state: HAStage['state'] = 'staged', item = reservation()): HAStage {
  const { createdAt, expiresAt } = item
  return {
    id: stageId, reservationId: item.id, state, createdAt, updatedAt: createdAt, expiresAt,
    members: (['A', 'B', 'C'] as const).map(seat => ({
      seat, nodeId: 'node-' + seat.toLowerCase(), state: 'verified', sha256: seat.toLowerCase().repeat(64),
    })),
  }
}

export function setupAllocation(appServices?: Inventory['appServices'], clusters = false) {
  const item = reservation()
  const files = stage('staged', item)
  const scope = 'sbi-ha-' + item.id
  const allocation: HAAllocation = {
    id: item.id, stageId, state: 'allocated', scope, configSha256: 'f'.repeat(64), createdAt: item.createdAt,
    plan: item.plan, members: files.members, database: { scope, isolation: 'lab-only, private service aliases, credentials omitted' },
  }
  const data = {
    reservations: [item] as HAReservation[], stages: [files] as HAStage[], allocations: [] as HAAllocation[], servers: [] as HAServer[],
    gateways: [] as HAGateway[], gatewayStatus: 200,
    apps: [] as HAApp[], appStatus: 200,
    writers: [] as HAWriter[], writerStatus: 200,
    switches: [] as HASwitch[], switchStatus: 200,
    standbys: [] as HAStandby[], standbyStatus: 200,
    dcs: [] as HADCS[], dcsStatus: 200, seeds: [] as HASeed[], seedStatus: 200, primaries: [] as HAPrimary[], primaryStatus: 200,
    appServices, dataPurges: undefined as Record<string,string> | undefined, runtimeCleanups: undefined as Record<string,string> | undefined, maintenanceRuns: undefined as Record<string,string> | undefined, shutdowns: undefined as Record<string, string> | undefined, maintenance: {} as Record<string, string>,
    trust: [] as HATrust[], trustStatus: 200, workspaces: [] as HAWorkspace[], workspaceStatus: 200,
    unavailable: '', respond: (_url: RequestInfo | URL): Response | Promise<Response> => { throw new Error('unexpected request') },
  }
  function commit(pending = false) {
    data.reservations = []
    data.stages = pending ? [stage('discarding', item)] : []
    data.allocations = [allocation]
  }
  const fetcher = vi.fn(async (url: RequestInfo | URL, init?: RequestInit) => {
    if (url === path) return json({ ...inventory, appServices: data.appServices })
    if (url === data.unavailable) return json({ error: { message: 'Unable to confirm the request.' } }, 503)
    if (url === reservationsPath) return json({ reservations: data.reservations })
    if (url === stagesPath) return json({ stages: data.stages })
    if (url === allocationsPath) return json({ allocations: data.allocations })
    if (url === serversPath) return json({ servers: data.servers, maintenance: data.maintenance, shutdowns: data.shutdowns, dataPurges: data.dataPurges, runtimeCleanups: data.runtimeCleanups, maintenanceRuns: data.maintenanceRuns })
    if (url === '/api/ha/gateways') return json({ gateways: data.gateways }, data.gatewayStatus)
    if (url === '/api/ha/apps') return json({ apps: data.apps }, data.appStatus)
    if (url === '/api/ha/writers') return json({ writers: data.writers }, data.writerStatus)
    if (url === '/api/ha/switches') return json({ switches: data.switches }, data.switchStatus)
    if (url === '/api/ha/standbys') return json({ standbys: data.standbys }, data.standbyStatus)
    if (url === '/api/ha/primaries') return json({ primaries: data.primaries }, data.primaryStatus)
    if (url === '/api/ha/seeds') return json({ seeds: data.seeds }, data.seedStatus)
    if (url === '/api/ha/dcs') return json({ dcs: data.dcs }, data.dcsStatus)
    if (url === trustPath) return json({ trust: data.trust }, data.trustStatus)
    if (url === workspacesPath) return json({ workspaces: data.workspaces }, data.workspaceStatus)
    return data.respond(url)
  })
  if (!clusters) mount(fetcher, true)
  const user = userEvent.setup()
  const open = () => user.click(screen.getByRole('button', { name: 'View reservations' }))
  const writes = () => fetcher.mock.calls.filter(([, init]) => init?.method)
  const readCounts = () => [reservationsPath, stagesPath, allocationsPath].map(key =>
    fetcher.mock.calls.filter(([url]) => url === key).length)
  return { item, files, allocation, data, commit, fetcher, user, open, writes, readCounts }
}

export function setupServer(services?: Inventory['appServices'], clusters = false) {
  const fixture = setupAllocation(services, clusters)
  const { allocation } = fixture
  fixture.commit()
  const server: HAServer = {
    id: allocation.id, allocationId: allocation.id, slug: 'team-1', scope: allocation.scope, generation: 1, state: 'prepared',
    configSha256: allocation.configSha256, manifestSha256: 'e'.repeat(64), createdAt: allocation.createdAt,
    members: allocation.members.map((m, i) => ({
      seat: m.seat, nodeId: m.nodeId, generation: i + 4, initialization: i ? 'standby_clone' : 'bootstrap',
      ports: { http: 8000, ...(i !== 2 ? { session: 8001, transaction: 8002 } : {}), ...(i !== 1 ? { writer: 8003 } : {}) },
      replicas: { gateway: 1, postgrest: 1, auth: 1, storage: 1, functions: 1, supavisor: 1 },
    })),
  }
  return { ...fixture, server, serverReads: () => fixture.fetcher.mock.calls.filter(([url]) => url === serversPath).length }
}

export function setupDCS(remaining = 3600_000, services?: Inventory['appServices'], clusters = false) {
  const fixture = setupServer(services, clusters)
  const { server, data } = fixture
  data.servers = [server]
  const workspace: HAWorkspace = {
    id: 'b'.repeat(32), serverId: server.id, manifestSha256: server.manifestSha256, state: 'ready',
    createdAt: server.createdAt, updatedAt: server.createdAt,
    members: server.members.map(({ seat, nodeId }, i) => ({
      seat, nodeId, state: 'verified', sha256: String(i + 1).repeat(64),
    })),
  }
  data.workspaces = [workspace]
  const trustId = 'c'.repeat(32)
  data.trust = [{ ...workspace, id: trustId, state: 'installed', expiresAt: new Date(Date.now() + remaining).toISOString() }]
  const run: HADCS = {
    ...workspace, id: 'f'.repeat(32), workspaceId: workspace.id, trustId, state: 'running',
    members: workspace.members.map(({ seat, nodeId }) => ({ seat, nodeId, state: 'started' })),
  }
  return { ...fixture, run }
}

export function setupPrimary(remaining?: number, services?: Inventory['appServices'], clusters = false) {
  const fixture = setupDCS(remaining, services, clusters)
  const { data, run } = fixture
  const seed: HASeed = {
    id: '3'.repeat(32), serverId: run.serverId, workspaceId: run.workspaceId, dcsId: '2'.repeat(32),
    manifestSha256: run.manifestSha256, state: 'initialized', systemId: '18446744073709551615',
    createdAt: run.createdAt, updatedAt: run.updatedAt,
  }
  const primary: HAPrimary = { ...seed, id: '1'.repeat(32), seedId: seed.id, dcsId: run.id, state: 'running' }
  data.dcs = [run]
  data.seeds = [seed]
  return { ...fixture, seed, primary }
}
