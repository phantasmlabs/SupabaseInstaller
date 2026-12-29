import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { useState } from 'react'
import { apiFetch } from '@/api/client'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Input } from '@/components/ui/input'

const path = '/api/ha/recoveries'
const queryKey = ['ha-preflight', 'recoveries']
const hint = 'text-sm text-muted-foreground'
type Enrollment = {
  projectId: string; systemId: string; attempt: string; manifestSHA256: string
  controller: string; witness: string; term: string; publicKey: string
}
type RecordRow = Omit<Enrollment, 'publicKey'> & {
  state: 'healthy' | 'degraded' | 'fenced' | 'stale' | 'pending' | 'retired'
  primary: string; standbys: string[]; revision: number; observedAt?: string
}

function enrollment(text: string): Enrollment | undefined {
  try {
    const data = JSON.parse(text)
    const { projectId, systemId, attempt, manifestSHA256, controller, witness, term, publicKey } = data
    if (Object.keys(data).length !== 8 || controller === witness ||
        ![projectId, controller, witness].every(v => typeof v === 'string' && /^[A-Za-z0-9_-]{1,128}$/.test(v)) ||
        ![systemId, term].every(v => typeof v === 'string' && /^[1-9]\d{0,19}$/.test(v) && BigInt(v) < 2n ** 64n) ||
        typeof attempt !== 'string' || !/^[a-f0-9]{32}$/.test(attempt) ||
        ![manifestSHA256, publicKey].every(v => typeof v === 'string' && /^[a-f0-9]{64}$/.test(v))) return
    return { projectId, systemId, attempt, manifestSHA256, controller, witness, term, publicKey }
  } catch { return }
}

export function useRecoveryList(enabled: boolean) {
  return useQuery({
    enabled, queryKey, gcTime: 0, refetchInterval: 30000, retry: false,
    queryFn: ({ signal }) => apiFetch<{ recoveries: RecordRow[] }>(path, { signal }),
  })
}

export function RecoveredClusters({ projectId }: { projectId?: string } = {}) {
  const client = useQueryClient()
  const [draft, setDraft] = useState('')
  const [confirm, setConfirm] = useState('')
  const [retiring, setRetiring] = useState<RecordRow>()
  const item = enrollment(draft)
  const list = useRecoveryList(true)
  const mutation = useMutation({
    retry: false, networkMode: 'always',
    mutationFn: async (input: Enrollment | RecordRow) => {
      const creating = !('revision' in input)
      const row = creating
        ? await apiFetch<RecordRow>(path, { method: 'POST', body: JSON.stringify(input) })
        : await apiFetch<RecordRow>(path + '/' + encodeURIComponent(input.projectId) + '?revision=' + input.revision, { method: 'DELETE' })
      if (row.projectId !== input.projectId || row.attempt !== input.attempt || row.term !== input.term ||
          (creating ? row.state === 'retired' : row.state !== 'retired')) throw new Error('Unexpected registration receipt.')
    },
    onSuccess: () => { setDraft(''); setConfirm(''); setRetiring(undefined) },
    onSettled: () => client.invalidateQueries({ queryKey }),
  })
  const locked = !list.isSuccess || mutation.isPending
  return <Card>
    <CardHeader>
      <CardTitle>Recovered clusters</CardTitle>
      <p className={hint}>Track signed reports from regional controllers. Registration does not change routing or write access.</p>
    </CardHeader>
    <CardContent className="space-y-4">
      {list.isError && <p role="alert">Recovery inventory unavailable. Refresh clusters to retry.</p>}
      {list.isSuccess && projectId && !list.data.recoveries.some(r => r.projectId === projectId) && <p role="alert">Registration unavailable</p>}
      {list.isSuccess && list.data.recoveries.filter(r => !projectId || r.projectId === projectId).map(row => {
        const live = row.state === 'healthy' || row.state === 'degraded'
        const selected = retiring?.projectId === row.projectId && retiring.revision === row.revision
        return <section key={row.projectId} aria-label={'Recovery ' + row.projectId} className="space-y-2 border-t pt-3">
          <div className="flex flex-wrap items-center gap-3">
            <strong>{row.projectId}</strong>
            <Badge variant={row.state === 'healthy' ? 'secondary' : live || row.state === 'fenced' || row.state === 'stale' ? 'destructive' : 'outline'}>{row.state}</Badge>
            {live && <span>Primary {row.primary} · Standbys {row.standbys.join(', ') || 'None'}</span>}
            {row.state !== 'retired' && !selected && <Button className="ml-auto" variant="outline" size="sm"
              disabled={locked} onClick={() => setRetiring(row)}>Retire registration</Button>}
          </div>
          <p className={hint}>System {row.systemId} · {row.controller} · Witness {row.witness} · Term {row.term}</p>
          {row.observedAt && <p className={hint}>Last report {new Date(row.observedAt).toLocaleString()}</p>}
          {selected && <div className="flex flex-wrap items-center gap-2">
            <p>Stop accepting this controller’s reports? The cluster will keep running.</p>
            <Button size="sm" disabled={locked} variant="destructive" onClick={() => mutation.mutate(row)}>Confirm retirement</Button>
            <Button size="sm" variant="outline" onClick={() => setRetiring(undefined)}>Cancel</Button>
          </div>}
        </section>
      })}
      {!projectId && <details className="space-y-3">
        <summary className="cursor-pointer text-sm font-medium">Register a recovery</summary>
        <p className={hint}>Paste only the public enrollment JSON from the original recovery installation. Verify the signing key independently.</p>
        <textarea aria-label="Public enrollment JSON" className="min-h-24 w-full rounded-md border bg-background p-2 font-mono text-sm"
          value={draft} maxLength={4096} disabled={mutation.isPending} onChange={event => { setDraft(event.target.value); setConfirm('') }} />
        {draft && !item && <p role="alert">Invalid enrollment. Check the public file and its fields.</p>}
        {item && <>
          <p>{item.projectId} · System {item.systemId} · {item.controller} · Witness {item.witness} · Term {item.term}</p>
          <p className={hint}>Public key <code>{item.publicKey}</code></p>
          <label className="block">Type {item.projectId} to register
            <Input value={confirm} autoComplete="off" onChange={event => setConfirm(event.target.value)} />
          </label>
          <Button disabled={locked || confirm !== item.projectId} onClick={() => mutation.mutate(item)}>Register controller</Button>
        </>}
      </details>}
      {mutation.isError && <p role="alert">{mutation.error.message} Check the current registration before retrying.</p>}
    </CardContent>
  </Card>
}
