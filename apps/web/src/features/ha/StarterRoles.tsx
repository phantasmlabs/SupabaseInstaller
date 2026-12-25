import { Check, Database, Layers, Server, ShieldCheck } from 'lucide-react'

const roles = {
  worker: { title: 'App worker', icon: Server, detail: 'Runs REST and Edge Functions using the shared database.' },
  standby: { title: 'DB standby', icon: Database, detail: 'Reserves the server for a synchronized copy of PostgreSQL.' },
  mixed: { title: 'Mixed node', icon: Layers, detail: 'Runs the database standby and application replicas on one server.' },
  witness: { title: 'Witness', icon: ShieldCheck, detail: 'Provides an independent vote for failover. Stores no project database.' },
}
export type Role = keyof typeof roles
export type Starter = {
  entry?: {phase: 'available' | 'deploying' | 'ready' | 'degraded' | 'blocked'; message?: string; address?: string; managed?: boolean; cacheTable?: string; vip?: string; vipMode?: 'l2' | 'aliyun-havip'; holder?: string}
  phase: string; witnessFirst?: boolean; message?: string; primary?: string; standby?: string; witness?: string
  available: boolean; synchronous: boolean; automatic: boolean
}
export type Member = { name: string; control?: boolean; role?: Role | 'primary' }

export function memberLabel(node: Member) {
  if (node.role === 'primary') return 'Primary'
  if (node.role && Object.hasOwn(roles, node.role)) return roles[node.role].title
  return node.control ? 'Control plane' : 'Worker'
}

export function roleEnabled(role: Role, starter?: Starter) {
  if (role === 'worker') return true
  if (!starter?.available || !Object.hasOwn(roles, role)) return false
  if (starter.phase === 'single' && !starter.standby && !starter.witness)
    return role !== 'witness' || starter.witnessFirst === true
  if (role === 'witness')
    return starter.phase === 'awaiting-witness' && !!starter.standby && !starter.witness && starter.synchronous
  return starter.phase === 'awaiting-standby' && !!starter.witness && !starter.standby
}

export function RolePicker({ role, starter, change }: {role: Role; starter: Starter; change: (role: Role) => void}) {
  return <fieldset className="sp-roles">
    <legend>Server role</legend>
    <div>{(Object.keys(roles) as Role[]).map(value => {
      const { title, icon: Icon } = roles[value]
      return <label key={value}>
        <input name="role" type="radio" value={value} className="sr-only" disabled={!roleEnabled(value, starter)}
          checked={role===value} onChange={()=>change(value)} />
        <Icon/>{title}{role===value && <Check/>}
      </label>
    })}</div>
    <p aria-live="polite">{!starter.available
      ? starter.message || 'Only app workers are available. The failover controller is unavailable.'
      : starter.phase === 'single' && !starter.witnessFirst
        ? role === 'worker' ? 'Choose DB standby or Mixed node to start replication. Add a witness once the standby is in sync.'
          : roles[role].detail + ' Add a witness later for automatic failover.'
      : role === 'worker' && starter.phase === 'single' ? 'Choose a data server or a preauthorized witness to start Elastic HA.'
      : starter.phase === 'awaiting-witness' && !starter.synchronous ? 'Wait for the standby to finish syncing before adding a witness.'
      : role === 'worker' && starter.phase === 'awaiting-witness' ? 'Choose Witness on an independent server to enable automatic failover after health checks.'
      : role === 'worker' && starter.phase === 'awaiting-standby' ? 'Choose a DB standby or mixed node to set up replication.'
      : roles[role].detail}</p>
  </fieldset>
}

export function RoleSummary({role}: {role:Role}) {
  if (!Object.hasOwn(roles, role)) return null
  const { title, icon:Icon, detail } = roles[role]
  return <div className="cc-hint"><Icon/><div><strong>{title}</strong><p>{detail}</p></div></div>
}

export function StarterStatus({ starter, blocked }: {starter?: Starter; blocked?: boolean}) {
  if (!starter || (!starter.standby && !starter.witness)) return null
  return <div className="sp-starter" aria-label="Elastic HA status" role="group">
    <strong><ShieldCheck/>Elastic HA</strong>
    <span>{starter.phase === 'degraded' ? 'Degraded' : starter.phase === 'synchronizing' ? 'Synchronizing' : starter.standby ? starter.synchronous ? 'Synchronous replication' : 'Sync unconfirmed' : 'Standby needed'}</span>
    <span>{starter.witness ? 'Witness · '+starter.witness : 'Witness needed'}</span>
    <span>{blocked && starter.automatic ? 'Automatic failover unconfirmed' : starter.automatic && starter.witness && starter.standby && starter.synchronous ? 'Automatic failover enabled' : 'Automatic failover off'}</span>
  </div>
}
