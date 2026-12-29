import type { HostResources } from '@/api/types'

export type Member = {
  nodeId: string
  generation: number
  http: boolean
  sql: boolean
  writer: boolean
}

export type Ingress = {
  httpHost: string
  sqlHost: string
  writerHost: string
  httpPort: number
  sessionPort: number
  transactionPort: number
  writerPort: number
  tls: string
  applications: string
  management: string
  session: string
  transaction: string
  direct: string
}

export type Service = {
  name: string
  replicas: number[]
  minimumReady: number
  surge: number
  path: string
  pool: number
}

export const budgetLabels = {
  maxConnections: 'PostgreSQL max connections',
  poolerInternal: 'Internal pool per Supavisor',
  poolerClients: 'Client limit per Supavisor',
  externalClients: 'External pooled clients',
  realtime: 'Realtime pool (single active)',
  otherDirect: 'Other direct pools',
  directClients: 'Direct SQL clients',
  reconnect: 'Reconnect reserve',
  operations: 'Operations reserve',
  freeCores: 'Idle CPU cores',
  freeMemoryGiB: 'Free memory (GiB)',
  freeDiskGiB: 'Free disk (GiB)',
}

export type Plan = {
  mode: 'ha'
  members: Member[]
  ingress: Ingress
  replication: string
  requireZeroLoss: boolean
  allowWritePause: boolean
  storage: string
  sourceProjectId: string
  recoveryPointId: string
  services: Service[]
  budget: Record<keyof typeof budgetLabels, number>
}

type Agent = {
  id: string
  generation: number
  failureDomain: string
  state: string
  online: boolean
  capabilityVersion: number
  capabilities: string[]
  lastSeen?: string
}

export const extraServices = ['auth', 'storage', 'supavisor'] as const
export type Inventory = {
  appServices?: (typeof extraServices[number])[]
  nodes: Agent[]
  sources: { id: string; slug: string; revision: number }[]
  minPort: number
  maxPort: number
  example: Plan
}

export type History = {
  enabled: boolean
  jobs: {
    status: string
    scope?: string
    operationId: string
    backup?: { backupId: string; projectId: string; scope?: string; revision: number; createdAt: string }
  }[]
}

type Issue = { code: string; message: string }

export type SeatCapacity = {
  seat: string
  nodeId: string
  usable: boolean
  replicas: number
  backend: number
  poolClients: number
  poolCapacity: number
  resources?: { cpuMilliSpare: number; memoryMiBSpare: number; diskGiBSpare: number }
}

export type Report = {
  capacityBySeat?: SeatCapacity[]
  checkedAt: string
  deploymentAllowed: false
  issues: Issue[]
  releaseBlockers: Issue[]
  members: (Agent & { agentSha256?: string; resources?: HostResources; freePorts: number[]; usable: boolean })[]
  recovery?: { backupId: string; createdAt: string; revision: number; postgresVersion: number; templateSha256: string; imageId: string }
  connections: { limit: number; steady: number; overlap: number; operations: number; reconnect: number; headroom: number; poolClients: number; poolCapacity: number }
  reconnectPlan?: { backendPeak: number; backendBatch: number; backendWaves: number; poolPeak: number }
  services: { name: string; planned: number; usable: number; minimumReady: number; surge: number; backend: number; poolClients: number; oneLossMargin: number }[]
  domainLoss: {
    domain: string; survivingMembers: number; http: number; sql: number; writer: number
    poolMargin: number; serviceMargins: Record<string, number>
    poolReconnect?: { survivingCapacity: number; overlapSlots: number; waves: number }
  }[]
}

export const serviceLabels: Record<string, string> = {
  gateway: 'Gateway', postgrest: 'PostgREST', auth: 'Auth', storage: 'Storage', functions: 'Functions', supavisor: 'Supavisor',
}

export const seats = ['A', 'B', 'C']

export const reservationKeys = {
  reservations: ['ha-preflight', 'reservations'],
  stages: ['ha-preflight', 'stages'],
  allocations: ['ha-preflight', 'allocations'],
  servers: ['ha-preflight', 'servers'],
} as const

export type HAReservation = {
  id: string
  plan: Plan
  report: Report
  createdAt: string
  expiresAt: string
}

export type ReservationMember = {
  nodeId: string
  seat: string
  ports: Record<string, number>
  services: Record<string, number>
  verified: boolean
  message: string
}

export type ReservationVerification = {
  report: Report
  verified: boolean
  members: ReservationMember[]
  databasePreview?: Record<string, unknown>
}

export type HAStage = {
  id: string
  reservationId: string
  state: 'staging' | 'staged' | 'discarding' | 'discarded'
  createdAt: string
  updatedAt: string
  expiresAt: string
  members: {
    seat: 'A' | 'B' | 'C'
    nodeId: string
    state: 'pending' | 'staged' | 'verified' | 'discarded'
    sha256: string
  }[]
}

export type HAAllocation = {
  id: string
  stageId: string
  scope: string
  state: 'allocated'
  configSha256: string
  createdAt: string
  plan: Plan
  members: HAStage['members']
  database: Record<string, unknown>
}

export type HAServer = {
  id: string
  allocationId: string
  scope: string
  slug: string
  state: 'prepared' | 'retired'
  configSha256: string
  manifestSha256: string
  generation: 1
  createdAt: string
  members: {
    seat: 'A' | 'B' | 'C'
    nodeId: string
    generation: number
    initialization: 'bootstrap' | 'standby_clone'
    ports: Record<string, number>
    replicas: Record<string, number>
  }[]
}

type NodeFileStatus = {
  id: string
  serverId: string
  manifestSha256: string
  createdAt: string
  updatedAt: string
  members: {
    seat: 'A' | 'B' | 'C'
    nodeId: string
    state: 'pending' | 'verified' | 'removed'
    sha256: string
  }[]
}

export type HATrust = NodeFileStatus & {
  state: 'installing' | 'installed' | 'removing'
  expiresAt: string
}

export type HAWorkspace = NodeFileStatus & {
  state: 'preparing' | 'ready' | 'removing'
}

export type HADCS = {
  id: string
  serverId: string
  workspaceId: string
  trustId: string
  manifestSha256: string
  createdAt: string
  updatedAt: string
  state: 'starting' | 'running' | 'stopping'
  members: {
    seat: 'A' | 'B' | 'C'
    nodeId: string
    state: 'pending' | 'started' | 'stopped'
  }[]
}

export type HASeed = {
  id: string
  serverId: string
  dcsId: string
  workspaceId: string
  manifestSha256: string
  state: 'initializing' | 'initialized'
  systemId: string
  createdAt: string
  updatedAt: string
}

export type HAPrimary = Omit<HASeed, 'state'> & {
  seedId: string
  state: 'starting' | 'running' | 'stopping' | 'stopped'
}

export type HAStandby = HAPrimary & {
  primaryId: string
  seat: 'B' | 'C'
  nodeId: string
}

export type HASwitch = Pick<HAPrimary, 'id' | 'serverId' | 'systemId' | 'createdAt' | 'updatedAt'> & {
  primaryId: string
  leader: 'A' | 'B' | 'C'
  target: 'A' | 'B' | 'C'
  state: 'switching' | 'active' | 'closed'
}

export type HAWriter = Omit<HAStandby, 'seat'> & {
  seat: 'A' | 'B' | 'C'
  port: 5432
}

export type HAApp = Omit<HAWriter, 'port'> & {
  authApi?: string
  authSite?: string
  authManualLinking?: boolean
  authEgress?: string
  auth?: number
  storage?: number
  supavisor?: number
  storageBackendSHA256?: string
  requireJwt?: boolean
  rest: number
  functions: number
}

export type HAGateway = Pick<HAApp, 'id' | 'serverId' | 'primaryId' | 'seat' | 'nodeId' | 'state' | 'createdAt' | 'updatedAt'> & {
  apps: HAApp[]
  perSeat?: boolean
  localOnly?: boolean
}
