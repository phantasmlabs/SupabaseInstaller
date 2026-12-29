import { Badge } from '@/components/ui/badge'
import { seats, serviceLabels, type Plan, type ReservationMember } from './types'
import { seatAllocation } from './seats'

const hint = 'text-[13px] leading-5 text-muted-foreground'
const portLabels: Record<string, string> = { http: 'HTTP', session: 'Session SQL', transaction: 'Transaction SQL', writer: 'Writer' }

export function downloadJSON(value: object, fileName: string) {
  const blob = new Blob([JSON.stringify(value, null, 2)], { type: 'application/json' })
  const url = URL.createObjectURL(blob)
  const link = document.createElement('a')
  link.download = fileName
  link.href = url
  link.click()
  window.setTimeout(URL.revokeObjectURL.bind(URL, url), 1000)
}

export function Seat({ plan, index, checked, sha256, initialization }: {
  plan: Plan; index: number; checked?: ReservationMember; sha256?: string; initialization?: 'bootstrap' | 'standby_clone'
}) {
  const { budget } = plan
  const member = plan.members[index]
  const { ports, services } = seatAllocation(plan, index)
  return <section className="min-w-0 space-y-2 rounded-md bg-muted/40 p-3" aria-label={(sha256 ? 'Allocated seat ' : 'Reserved seat ') + seats[index]}>
    <h3 className="font-medium">Seat {seats[index]} · {member.nodeId}</h3>
    <p className={hint}>Generation {member.generation} · Database copy · Voter</p>
    {initialization && <p className={hint}>Startup plan · {initialization === 'bootstrap' ? 'Bootstrap' : 'Standby clone'}</p>}
    <div className="flex flex-wrap gap-1.5">
      {Object.entries(ports).map(([key, port]) => <Badge key={key} variant="outline">{portLabels[key] ?? key} {port}</Badge>)}
      {!Object.keys(ports).length && <span className={hint}>No ingress ports</span>}
    </div>
    <p className={hint}>{Object.entries(services).filter(([, n]) => n > 0).map(([key, n]) =>
      (serviceLabels[key] ?? key) + ' × ' + n).join(' · ') || 'No application replicas'}</p>
    {sha256 && <>
      <p className={hint}>{budget.freeCores} CPU cores · {budget.freeMemoryGiB} GiB memory · {budget.freeDiskGiB} GiB disk</p>
      <p className="text-xs text-muted-foreground">Seat SHA-256 <code className="break-all">{sha256}</code></p>
    </>}
    {checked && <p className={checked.verified ? 'font-medium' : 'font-medium text-destructive'}>
      {checked.verified ? 'Verified' : 'Check failed'}{checked.message && ' · ' + checked.message}
    </p>}
  </section>
}
