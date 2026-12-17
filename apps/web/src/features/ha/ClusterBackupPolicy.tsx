import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { useState } from 'react'
import { apiFetch } from '@/api/client'
import { Button } from '@/components/ui/button'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Input } from '@/components/ui/input'
import { downloadJSON } from './PlanDetails'
import type { HAServer } from './types'

interface Policy {
  serverId: string
  systemId: string
  revision: number
  timeUTC: string
  enabled: boolean
  timerDropIn: string
  identity: string
}

const time = /^([01]\d|2[0-3]):[0-5]\d$/
const note = 'text-sm text-muted-foreground'

function check(raw: Policy, id: string) {
  const { serverId, systemId, revision, timeUTC, enabled, timerDropIn, identity } = raw
  if (serverId !== id || typeof systemId !== 'string' || !/^[1-9]\d{0,19}$/.test(systemId) ||
    BigInt(systemId) > BigInt('18446744073709551615') || !Number.isSafeInteger(revision) || revision < 0 ||
    typeof enabled !== 'boolean' || typeof timeUTC !== 'string' || !time.test(timeUTC) ||
    identity !== 'SYSTEM_ID=' + systemId + '\n' ||
    timerDropIn !== '[Timer]\nOnCalendar=\nOnCalendar=*-*-* ' + timeUTC + ':00 UTC\n') {
    throw new Error('Unexpected backup policy. Refresh the cluster identity.')
  }
  return { serverId, systemId, revision, timeUTC, enabled, timerDropIn, identity }
}

export function BackupEditor({ id }: { id: string }) {
  const client = useQueryClient()
  const key = ['ha-backup-policy', id]
  const url = '/api/ha/servers/' + id + '/backup-policy'
  const query = useQuery({
    queryKey: key, gcTime: 0, retry: false, refetchOnWindowFocus: false,
    queryFn: async ({ signal }) => check(await apiFetch<Policy>(url, { signal }), id),
  })
  const [draft, setDraft] = useState<Policy>()
  const save = useMutation({
    retry: false, networkMode: 'always',
    mutationFn: async ({ revision, systemId, enabled, timeUTC }: Policy) => {
      const result = check(await apiFetch<Policy>(url, {
        method: 'PUT', body: JSON.stringify({ revision, systemId, enabled, timeUTC }),
      }), id)
      if (result.revision !== revision + 1 || result.systemId !== systemId ||
        result.timeUTC !== timeUTC || result.enabled !== enabled) throw new Error('Unexpected policy receipt.')
      return result
    },
    onSuccess: result => {
      client.setQueryData(key, result)
      setDraft(undefined)
    },
  })
  if (query.isPending) return <p role="status">Reading policy…</p>
  const reload = () => { save.reset(); setDraft(undefined); void query.refetch() }
  if (query.isError) return <p role="alert">{query.error.message} <Button variant="outline" onClick={reload}>Reload policy</Button></p>
  const saved = query.data
  const current = draft ?? saved
  const locked = save.isPending || query.isFetching || save.isError ||
    current.systemId !== saved.systemId || current.revision !== saved.revision
  const changed = current.enabled !== saved.enabled || current.timeUTC !== saved.timeUTC
  return <div className="space-y-3">
    <details className={note}><summary className="cursor-pointer">Policy details</summary>
      <p>Server {id} · PostgreSQL system {saved.systemId} · Revision {saved.revision}</p>
    </details>
    <div className="flex flex-wrap items-center gap-4">
      <label className="flex items-center gap-2 text-sm"><input type="checkbox" checked={current.enabled} disabled={locked}
        onChange={e => setDraft({ ...current, enabled: e.target.checked })} />Enable daily backup</label>
      <label className="flex items-center gap-2 text-sm">Start time (UTC)
        <Input className="w-36" type="time" value={current.timeUTC} disabled={locked}
          onChange={e => setDraft({ ...current, timeUTC: e.target.value })} /></label>
    </div>
    <p className={note}>The timer may delay startup by up to 15 minutes. Save, download and apply the policy on the backup host with install-ha-backup.py. This also applies to disabling backups.</p>
    <div className="flex flex-wrap gap-2">
      <Button disabled={locked || !changed || !time.test(current.timeUTC)} onClick={() => save.mutate(current)}>Save policy</Button>
      <Button variant="outline" disabled={locked || changed || !saved.revision}
        onClick={() => downloadJSON(saved, 'backup-' + id + '-r' + saved.revision + '.json')}>Download policy</Button>
      <Button variant="ghost" disabled={save.isPending || query.isFetching} onClick={reload}>Reload policy</Button>
    </div>
    {save.isError && <p role="alert">{save.error.message} Reload before editing or exporting.</p>}
    {save.isSuccess && !changed && <p role="status">Policy saved in Manager. Apply revision {saved.revision} on the backup host.</p>}
  </div>
}

export function ClusterBackupPolicy() {
  const [id, select] = useState('')
  const servers = useQuery({
    queryKey: ['ha-backup-servers'], gcTime: 0, retry: false,
    queryFn: async ({ signal }) => {
      const data = await apiFetch<{ servers: HAServer[] }>('/api/ha/servers', { signal })
      return data.servers.filter(s => s.state === 'prepared' && /^[a-f0-9]{32}$/.test(s.id) && s.id === s.allocationId)
    },
  })
  const selected = servers.data?.find(s => s.id === id)
  return <Card>
    <CardHeader><CardTitle>Cluster backup policy</CardTitle>
      <p className={note}>Online PostgreSQL backups require a running private primary. Protect objects and signing keys separately.</p>
    </CardHeader>
    <CardContent className="space-y-3">
      {servers.isError ? <p role="alert">Cluster inventory unavailable. <Button variant="outline" onClick={() => void servers.refetch()}>Reload clusters</Button></p>
        : servers.isPending ? <p>Loading clusters…</p> : !servers.data.length ? <p>No prepared clusters.</p> : <>
          <select aria-label="Private cluster" className="rounded-md border bg-background p-2 text-sm" value={selected?.id ?? ''}
            onChange={e => select(e.target.value)}>
            <option value="">Choose private cluster</option>
            {servers.data.map(s => <option key={s.id} value={s.id}>{s.slug}</option>)}
          </select>
          {selected && <BackupEditor key={selected.id} id={selected.id} />}
        </>}
    </CardContent>
  </Card>
}
