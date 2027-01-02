import { Card, CardContent } from '@/components/ui/card'
import { zodResolver } from '@hookform/resolvers/zod'
import { useForm, type Resolver } from 'react-hook-form'
import { Button } from '@/components/ui/button'
import type { DatabaseConfig } from '../../../api/types'
import { databaseSchema } from './schema'
import { SectionCard, NumberField, TextField, ReadOnlyField, SectionSaveButton, useResetOnServerRevision, type SectionSave } from './fields'
import { CapacityFields } from './CapacityFields'
import { capacityIssues, type CapacityContext } from './capacity'

interface Props extends CapacityContext {
  initial: DatabaseConfig
  savedHeadroom?: number
  revision: number
  onSave: SectionSave<DatabaseConfig>
  onRotate: () => void
}

export function DatabaseSection({ initial, revision, onSave, onRotate, savedHeadroom, ...context }: Props) {
  const schema = databaseSchema.superRefine((db, ctx) => {
    if (!db.capacity) return
    for (const message of capacityIssues(db.capacity, db.maxConnections, context)) {
      ctx.addIssue({ code: 'custom', path: ['capacity', 'root'], message })
    }
  })
  const form = useForm<DatabaseConfig>({ resolver: zodResolver(schema) as Resolver<DatabaseConfig>, defaultValues: initial })
  useResetOnServerRevision(form, initial, revision)
  const db = form.watch()
  const { isDirty, dirtyFields } = form.formState
  const setError = (name: string, message: string) => form.setError(name as never, { type: 'server', message })
  return <form id="configuration-database-form" onSubmit={form.handleSubmit(value => onSave({ value, dirty: dirtyFields, setError }))} className="space-y-5">
    <SectionCard title="Database" description="Postgres version and limits. Database service toggles are owned by Services.">
      <div className="space-y-4">
        <ReadOnlyField label="Postgres version" value={db.version} />
        <p className="rounded-lg border border-border p-3 text-sm text-muted-foreground">Direct PostgreSQL port is currently <strong>{context.services.directDb ? 'enabled' : 'disabled'}.</strong></p>
        <NumberField form={form} name="maxConnections" label="Maximum connections" min={1} max={100000} />
        <TextField form={form} name="sharedBuffers" label="Shared buffers" />
        <p className="rounded-lg border border-amber-500/40 bg-amber-500/5 p-3 text-sm text-muted-foreground">Changing maximum connections or shared buffers recreates PostgreSQL and briefly restarts dependent services.</p>
      </div>
      <ReadOnlyField label="Supported extensions" value={db.extensions.join(', ') || 'None supported by pinned runtime'} />
      <Button type="button" variant="destructive" onClick={onRotate}>Rotate database password</Button>
    </SectionCard>
    <Card><CardContent className="space-y-4">
      {(db.capacity || initial.capacity) && <p className="text-sm text-muted-foreground">Changes to runtime pools or resource limits recreate the affected services.</p>}
      {savedHeadroom !== undefined && <p className="text-sm text-muted-foreground">Saved connection budget leaves {savedHeadroom} PostgreSQL connections free.</p>}
      <CapacityFields {...context} value={db.capacity} maxConnections={db.maxConnections}
        onChange={value => form.setValue('capacity', value, { shouldDirty: true, shouldValidate: true })} />
    </CardContent></Card>
    <SectionSaveButton label="Database" disabled={!isDirty} />
  </form>
}
