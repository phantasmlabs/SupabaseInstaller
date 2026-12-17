import { Button } from '@/components/ui/button'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { seats, serviceLabels, type Inventory, type Plan } from './types'

export const steps = ['Nodes', 'Routing', 'Recovery', 'Capacity', 'Summary'] as const
export type Step = typeof steps[number]

const count = (n: number) => Number.isInteger(n) && n >= 0 ? n : '—'
const hint = 'text-[13px] leading-5 text-muted-foreground'

function Edit({ step, go }: { step: Step; go: (step: Step) => void }) {
  return <Button size="sm" variant="ghost" onClick={() => go(step)}>Edit {step.toLowerCase()}</Button>
}

export function PlanSummary({ plan, inventory, go }: {
  plan: Plan; inventory: Inventory; go: (step: Step) => void
}) {
  const { ingress, budget } = plan
  const nodes = plan.members.map(m => inventory.nodes.find(n => n.id === m.nodeId && n.state === 'active' && n.generation === m.generation))
  const domains = new Set(nodes.flatMap(node => node?.failureDomain ? [node.failureDomain] : []))
  const source = inventory.sources.find(s => s.id === plan.sourceProjectId)
  const roleSeats = (role: 'http' | 'sql' | 'writer') => plan.members.flatMap((m, i) => m[role] ? [seats[i]] : []).join(', ') || 'None'
  const paths = [ingress.applications, ingress.management, ingress.session, ingress.transaction, ingress.direct]
  return <section aria-label="Draft summary" className="min-w-0 space-y-4">
    <div>
      <h2 className="font-heading font-semibold">Review your draft</h2>
      <p className={hint}>These are planned settings. Run preflight to check the current Agents, recovery evidence and available capacity.</p>
    </div>
    <div className="space-y-2 border-t pt-3">
      <div className="flex flex-wrap items-center justify-between">
        <h3 className="font-medium">Failure domains · {domains.size} of 3</h3><Edit step="Nodes" go={go} />
      </div>
      {plan.members.map((m, i) => {
        const node = nodes[i]
        return <p key={i}>Seat {seats[i]} · {node
          ? [node.id, node.failureDomain || 'Unknown domain', 'Generation ' + node.generation, node.online ? 'Online' : 'Offline'].join(' · ')
          : m.nodeId ? m.nodeId + ' · Reselect this node' : 'Unassigned'}</p>
      })}
      {domains.size !== 3 && <p className="text-destructive">Choose three distinct failure domains to keep the votes independent.</p>}
    </div>
    <div className="space-y-2 border-t pt-3">
      <div className="flex flex-wrap items-center justify-between">
        <h3 className="font-medium">Endpoints and seats</h3><Edit step="Routing" go={go} />
      </div>
      <p>HTTP · {ingress.httpHost || 'Missing DNS'}:{count(ingress.httpPort)} · {roleSeats('http')}</p>
      <p>SQL · {ingress.sqlHost || 'Missing DNS'} · Session {count(ingress.sessionPort)} · Transaction {count(ingress.transactionPort)} · {roleSeats('sql')}</p>
      <p>Writer · {ingress.writerHost || 'Missing DNS'}:{count(ingress.writerPort)} · {roleSeats('writer')}</p>
      <p className={hint}>{ingress.tls === 'managed' ? 'Managed TLS' : 'External TLS'} · Direct SQL {ingress.direct === 'disabled' ? 'disabled' : 'enabled'}</p>
      {paths.includes('member') && <p className="text-destructive">A write path targets a fixed member. Check routing before failover.</p>}
    </div>
    <div className="space-y-2 border-t pt-3">
      <div className="flex flex-wrap items-center justify-between">
        <h3 className="font-medium">Replication and backup</h3><Edit step="Recovery" go={go} />
      </div>
      <p>{plan.replication === 'strict_sync' ? 'Strict synchronous' : 'Asynchronous'} · {plan.storage === 'shared' ? 'Shared storage' : 'Node-local files'}</p>
      <p className={hint}>Zero loss {plan.requireZeroLoss ? 'required' : 'not required'} · Write pauses {plan.allowWritePause ? 'allowed' : 'not allowed'}</p>
      <p>{!plan.sourceProjectId ? 'New project · No migration source' : source
        ? source.slug + ' · Revision ' + source.revision + ' · ' + (plan.recoveryPointId || 'Missing local point')
        : 'Migration source unavailable'}</p>
      {plan.sourceProjectId && <p className={hint}>Preflight must confirm that the selected point matches the source revision.</p>}
    </div>
    <div className="min-w-0 space-y-2 border-t pt-3">
      <div className="flex flex-wrap items-center justify-between">
        <h3 className="font-medium">Resources and replicas</h3><Edit step="Capacity" go={go} />
      </div>
      <p>Per seat · {count(budget.freeCores)} idle cores · {count(budget.freeMemoryGiB)} GiB free memory · {count(budget.freeDiskGiB)} GiB free disk</p>
      <p className={hint}>PostgreSQL limit {count(budget.maxConnections)} · Reconnect reserve {count(budget.reconnect)} · Operations reserve {count(budget.operations)}</p>
      <Table aria-label="Draft replica placement">
        <TableHeader><TableRow>{['Service', ...seats, 'Min', 'Extra', 'Pool'].map(name => <TableHead key={name}>{name}</TableHead>)}</TableRow></TableHeader>
        <TableBody>{plan.services.map(s => <TableRow key={s.name}>
          <TableCell>{serviceLabels[s.name] ?? s.name}
            {s.name !== 'gateway' && <div className={hint}>{s.path === 'pooler' ? 'Via Supavisor' : 'Direct'}</div>}
          </TableCell>
          {s.replicas.map((n, i) => <TableCell key={i}>{count(n)}</TableCell>)}
          <TableCell>{count(s.minimumReady)}</TableCell><TableCell>{count(s.surge)}</TableCell>
          <TableCell>{s.name === 'gateway' ? '—' : count(s.pool)}</TableCell>
        </TableRow>)}</TableBody>
      </Table>
    </div>
  </section>
}
