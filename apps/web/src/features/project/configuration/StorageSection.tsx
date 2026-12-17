import { useEffect, useState } from 'react'
import { zodResolver } from '@hookform/resolvers/zod'
import { useForm, type Resolver } from 'react-hook-form'
import type { StorageConfig } from '../../../api/types'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Input } from '@/components/ui/input'
import { storageSchema } from './schema'
import { SectionCard, Toggle, TextField, SecretEditor, SectionSaveButton, ReadOnlyField, useResetOnServerRevision, errorAt, type SectionSave } from './fields'

import { bytesPerMiB, maxUploadLimitMiB, uploadLimitBytes, uploadLimitError } from './uploadLimit'

export function StorageSection({ initial, revision, storageEnabled, onSave }: { initial: StorageConfig; revision: number; storageEnabled: boolean; onSave: SectionSave<StorageConfig> }) {
  const form = useForm<StorageConfig>({ resolver: zodResolver(storageSchema) as Resolver<StorageConfig>, defaultValues: initial }); useResetOnServerRevision(form, initial, revision)
  const storage = form.watch()
  const objectStorage = storage.backend !== 'local'
  const [invalidUploadInput, setInvalidUploadInput] = useState('')
  const invalidUploadLimit = Number.isNaN(storage.uploadFileSizeLimit)
  useEffect(() => {
    if (storage.backend !== 'r2') return
    if (storage.region !== 'auto') {
      form.setValue('region', 'auto', { shouldDirty: true, shouldValidate: true })
    }
    if (!storage.forcePathStyle) {
      form.setValue('forcePathStyle', true, { shouldDirty: true, shouldValidate: true })
    }
  }, [form, storage.backend, storage.forcePathStyle, storage.region])
  const setBackend = (backend: StorageConfig['backend']) => {
    const current = form.getValues()
    const next = {
      ...current,
      backend,
      endpoint: backend === 's3' ? current.endpoint : '',
      accountId: backend === 'r2' ? current.accountId : '',
      region: backend === 'r2' ? 'auto' : current.region,
      forcePathStyle: backend === 'r2' || current.forcePathStyle,
    }
    if (backend === 'local') {
      Object.assign(next, { bucket: '', region: '', endpoint: '', accountId: '', accessKeyId: '', forcePathStyle: false })
      next.secretAccessKey = current.secretAccessKeySet ? { action: 'remove' } : { action: '' }
      if (Number.isNaN(current.uploadFileSizeLimit)) next.uploadFileSizeLimit = initial.uploadFileSizeLimit
    } else if (current.backend !== backend && current.secretAccessKeySet) {
      next.secretAccessKey = { action: 'retain' }
    }
    form.reset(next, { keepDirty: true })
    form.setValue('backend', backend, { shouldDirty: true, shouldValidate: true })
  }
  const setUploadLimit = (raw: string) => {
    const bytes = uploadLimitBytes(raw)
    if (Number.isNaN(bytes)) setInvalidUploadInput(raw)
    form.setValue('uploadFileSizeLimit', bytes, { shouldDirty: true, shouldValidate: true })
  }
  const setError = (name: string, message: string) => form.setError(name as never, { type: 'server', message }); const backendError = errorAt(form.formState.errors, 'backend'); const secretError = errorAt(form.formState.errors, 'secretAccessKey')
  return <form id="configuration-storage-form" noValidate onSubmit={form.handleSubmit((value) => onSave({ value, dirty: form.formState.dirtyFields, setError }))} className="space-y-5"><SectionCard title="Storage" description="Storage enablement is owned by Services. Changing the backend does not move existing files. Copy your data before switching."><div className="rounded-lg border border-border p-3 text-sm text-muted-foreground">Storage service is currently <strong>{storageEnabled ? 'enabled' : 'disabled'}</strong>. Use the Services section to change it.</div><div><label htmlFor="storage-backend" className="text-sm font-medium">Backend</label><Select value={storage.backend} onValueChange={(value) => setBackend(value as StorageConfig['backend'])}><SelectTrigger id="storage-backend" aria-label="Storage backend" aria-invalid={Boolean(backendError)} aria-describedby={backendError ? 'storage-backend-error' : undefined} className="mt-1 w-full"><SelectValue placeholder="Choose backend" /></SelectTrigger><SelectContent><SelectItem value="local">Local filesystem</SelectItem><SelectItem value="s3">Generic S3</SelectItem><SelectItem value="aws-s3">AWS S3</SelectItem><SelectItem value="r2">Cloudflare R2</SelectItem></SelectContent></Select>{backendError && <p id="storage-backend-error" className="text-sm text-destructive">{backendError}</p>}</div><Toggle id="s3-compatible-api" label="Enable S3-compatible API" checked={storage.s3CompatibleApi} onChange={(value) => form.setValue('s3CompatibleApi', value, { shouldDirty: true, shouldValidate: true })} />{objectStorage ? <div className="space-y-4"><TextField form={form} name="bucket" label="Bucket" /><>{storage.backend === 'r2' ? <div className="space-y-2"><ReadOnlyField label="Region" value="auto" /><p className="text-sm text-muted-foreground">R2 uses auto for its S3 API region. Bucket location is managed in Cloudflare.</p>{initial.backend === 'r2' && initial.region !== 'auto' && <p className="text-sm text-muted-foreground">Save Storage to apply the corrected region.</p>}</div> : <TextField form={form} name="region" label="Region" />}</>{storage.backend === 's3' && <TextField form={form} name="endpoint" label="Endpoint" />}{storage.backend === 's3' && <p className="text-sm text-muted-foreground">For Alibaba Cloud OSS, use the regional HTTPS endpoint and turn off Force path style.</p>}{storage.backend === 'r2' && <TextField form={form} name="accountId" label="Account ID (R2)" />}<TextField form={form} name="accessKeyId" label="Access key ID" /><SecretEditor label="Secret access key" configured={storage.secretAccessKeySet} secret={storage.secretAccessKey} error={secretError} onChange={(value) => form.setValue('secretAccessKey', value, { shouldDirty: true, shouldValidate: true })} /><div>
    <label htmlFor="storage-upload-limit" className="text-sm font-medium">Upload limit (MiB)</label>
    <Input id="storage-upload-limit" type="number" min={1} max={maxUploadLimitMiB} step={1}
      value={invalidUploadLimit ? invalidUploadInput : Math.round(storage.uploadFileSizeLimit / bytesPerMiB)}
      onChange={(event) => setUploadLimit(event.target.value)}
      aria-invalid={invalidUploadLimit} aria-describedby={invalidUploadLimit ? 'storage-upload-limit-error' : undefined} />
    {invalidUploadLimit && <p id="storage-upload-limit-error" className="text-sm text-destructive">{uploadLimitError}</p>}
  </div>{storage.backend !== 'r2' && <Toggle id="force-path-style" label="Force path style" checked={storage.forcePathStyle} onChange={(value) => form.setValue('forcePathStyle', value, { shouldDirty: true, shouldValidate: true })} />}</div> : <ReadOnlyField label="Managed local path" value={storage.localPath || 'Server-scoped runtime path'} />}</SectionCard><SectionSaveButton label="Storage" disabled={invalidUploadLimit || !form.formState.isDirty} /></form>
}
