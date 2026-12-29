import type { Plan } from './types'

export function seatAllocation(plan: Plan, index: number) {
  const member = plan.members[index]
  const { ingress } = plan
  return {
    ports: {
      ...(member.http && { http: ingress.httpPort }),
      ...(member.sql && { session: ingress.sessionPort, transaction: ingress.transactionPort }),
      ...(member.writer && { writer: ingress.writerPort }),
    },
    services: Object.fromEntries(plan.services.map(s => [s.name, s.replicas[index]])),
  }
}

export function sameCounts(actual: Record<string, number>, expected: Record<string, number>) {
  return Boolean(actual) && Object.keys(actual).length === Object.keys(expected).length &&
    Object.entries(expected).every(([key, n]) => actual[key] === n)
}
