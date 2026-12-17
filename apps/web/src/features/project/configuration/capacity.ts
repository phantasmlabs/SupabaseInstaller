import { z } from 'zod'
import type { PoolerConfig, ProjectCapacity, RealtimeConfig, ServiceCapacity, Services } from '../../../api/types'

export const serviceLabels = {
  rest: 'PostgREST', auth: 'Auth', storage: 'Storage', functions: 'Edge Functions',
  supavisor: 'Supavisor', gateway: 'Gateway',
} as const

export const serviceNames = Object.keys(serviceLabels) as (keyof typeof serviceLabels)[]

const count = (min = 0, max = 100000) => z.number().int().min(min).max(max)
const limit = (minimum: number, maximum: number) => count(0, maximum).refine(
  value => value === 0 || value >= minimum,
  'Enter 0 or at least ' + minimum,
)
const service = z.object({
  pool: count(1), replicas: count(1, 64), surge: count(0, 64),
  cpuMillis: limit(10, 128000), memoryMiB: limit(6, 1048576),
})
const noDirectPool = service.extend({ pool: count(0, 0) })
export const capacitySchema = z.object({
  rest: service, auth: service, storage: service, functions: service,
  supavisor: noDirectPool, gateway: noDirectPool,
  operations: count(10), reconnect: count(1), otherDirect: count(),
  directClients: count(), externalClients: count(),
})

export function defaultCapacity(): ProjectCapacity {
  const service = (pool: number): ServiceCapacity => ({ pool, replicas: 1, surge: 0, cpuMillis: 0, memoryMiB: 0 })
  return {
    rest: service(10), auth: service(8), storage: service(6), functions: service(8),
    supavisor: service(0), gateway: service(0),
    operations: 10, reconnect: 5, otherDirect: 0, directClients: 0, externalClients: 0,
  }
}

export interface CapacityContext {
  services: Services
  pooler: PoolerConfig
  realtime: RealtimeConfig
}

// Match the opt-in project connection budget. Pooler clients do not
// consume a second PostgreSQL connection on top of the backend pools.
export function capacityBudget(capacity: ProjectCapacity, maxConnections: number, { services, pooler, realtime }: CapacityContext) {
  let steady = capacity.otherDirect + capacity.directClients
  let overlap = 0
  if (services.realtime) steady += realtime.databasePoolSize
  for (const name of serviceNames) {
    if (!services[name]) continue
    const spec = capacity[name]
    const perReplica = name === 'supavisor' ? 2 * pooler.poolSize + (pooler.internalDbPoolSize || 5) : spec.pool
    steady += perReplica * spec.replicas
    overlap += perReplica * spec.surge
  }
  const reserve = capacity.operations + capacity.reconnect
  const required = steady + overlap + reserve
  const clients = services.supavisor ? capacity.supavisor.replicas * pooler.maxClientConnections : 0
  return { steady, overlap, reserve, required, headroom: maxConnections - required, clients }
}

export function capacityIssues(capacity: ProjectCapacity, maxConnections: number, context: CapacityContext) {
  const budget = capacityBudget(capacity, maxConnections, context)
  const issues: string[] = []
  if (budget.headroom <= 0) issues.push('Set maximum connections above ' + budget.required + ' or reduce the connection budget.')
  if (capacity.externalClients > budget.clients) issues.push('Supavisor can accept up to ' + budget.clients + ' clients across active replicas.')
  return issues
}
