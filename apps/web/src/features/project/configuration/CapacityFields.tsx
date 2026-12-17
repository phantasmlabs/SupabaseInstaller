import { useId } from 'react'
import { Field, FieldError, FieldLabel } from '@/components/ui/field'
import { Input } from '@/components/ui/input'
import type { ProjectCapacity, ServiceCapacity } from '../../../api/types'
import { capacityBudget, capacityIssues, capacitySchema, defaultCapacity, serviceLabels, serviceNames, type CapacityContext } from './capacity'
import { Toggle } from './fields'

interface Props extends CapacityContext {
  maxConnections: number
  value?: ProjectCapacity
  onChange: (value: ProjectCapacity | undefined) => void
}

const limits = [
  ['pool', 'Pool per replica', 1, 100000],
  ['replicas', 'Active replicas', 1, 64],
  ['surge', 'Extra during rollout', 0, 64],
  ['cpuMillis', 'CPU (millicores)', 0, 128000],
  ['memoryMiB', 'Memory (MiB)', 0, 1048576],
] as const

const reserves = [
  ['operations', 'Operations reserve', 10],
  ['reconnect', 'Reconnect reserve', 1],
  ['otherDirect', 'Other direct pools', 0],
  ['directClients', 'Direct clients', 0],
  ['externalClients', 'Supavisor clients', 0],
] as const

function Quantity({ label, value, onChange, min, max, error }: {
  label: string; value: number; onChange: (n: number) => void; min: number; max: number; error?: string
}) {
  const id = useId()
  return <Field className="min-w-0">
    <FieldLabel htmlFor={id}>{label}</FieldLabel>
    <Input id={id} type="number" min={min} max={max} value={Number.isFinite(value) ? value : ''}
      aria-invalid={!!error} aria-describedby={error ? id + '-error' : undefined}
      onChange={event => onChange(event.currentTarget.valueAsNumber)} />
    {error && <FieldError id={id + '-error'}>{error}</FieldError>}
  </Field>
}

export function CapacityFields({ value, onChange, maxConnections, ...context }: Props) {
  const check = capacitySchema.safeParse(value)
  const errorAt = (path: string) => check.error?.issues.find(issue => issue.path.join('.') === path)?.message
  const budget = value && check.success ? capacityBudget(value, maxConnections, context) : undefined
  const issues = value && check.success ? capacityIssues(value, maxConnections, context) : []
  return <section aria-label="Project capacity" className="space-y-4">
    <Toggle label="Custom project capacity" checked={!!value}
      description="Set per-container resource limits and plan database connections. Leave off to keep the runtime profile defaults."
      onChange={enabled => onChange(enabled ? defaultCapacity() : undefined)} />
    {value && <>
      {budget && Number.isFinite(budget.headroom) && <div role="status" className="space-y-2 rounded-lg border border-border bg-muted/30 p-4 text-sm">
        <p className="font-medium">PostgreSQL connections · {budget.required} of {maxConnections} reserved</p>
        <p className="text-muted-foreground">{budget.steady} steady + {budget.overlap} rollout + {budget.reserve} operations and reconnects</p>
        <p>Supavisor clients · {value.externalClients} of {budget.clients}</p>
        {issues.map(issue => <p key={issue} className="text-destructive">{issue}</p>)}
      </div>}
      <p className="text-sm text-muted-foreground">Reserve at least one free PostgreSQL connection. Realtime uses its database pool. Supavisor includes both session and transaction pools plus its internal pool. Client slots are counted separately.</p>
      <div className="grid gap-4 sm:grid-cols-2 lg:grid-cols-3">
        {reserves.map(([key, label, min]) => <Quantity key={key} label={label} min={min} max={100000}
          value={value[key]} onChange={n => onChange({ ...value, [key]: n })} error={errorAt(key)} />)}
      </div>
      <p className="text-sm text-muted-foreground">Replica counts, rollout overlap and the Edge Functions pool reserve capacity only. They do not launch containers. CPU and memory limits apply per container. Enter 0 to inherit the runtime profile. Disabled services are excluded from the budget.</p>
      {serviceNames.map(name => {
        const service: ServiceCapacity = value[name]
        return <fieldset key={name} className="min-w-0 space-y-2 border-t border-border pt-3">
          <legend className="pr-2 text-sm font-medium">{serviceLabels[name]}{!context.services[name] && ' · Disabled'}</legend>
          <div className="grid gap-3 sm:grid-cols-2 lg:grid-cols-3">
            {limits.map(([key, label, min, max]) => key === 'pool' && (name === 'gateway' || name === 'supavisor') ? null :
              <Quantity key={key} label={name === 'functions' && key === 'pool' ? 'Direct reserve per replica' : label} min={min} max={max}
                value={service[key]} onChange={n => onChange({ ...value, [name]: { ...service, [key]: n } })} error={errorAt(name + '.' + key)} />)}
          </div>
        </fieldset>
      })}
    </>}
  </section>
}
