import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { useState } from 'react'
import { apiFetch } from '@/api/client'
import { Button } from '@/components/ui/button'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Input } from '@/components/ui/input'
import { AlertDialog, AlertDialogAction, AlertDialogCancel, AlertDialogContent, AlertDialogDescription, AlertDialogFooter, AlertDialogHeader, AlertDialogTitle } from '@/components/ui/alert-dialog'

type Policy = { Enabled: boolean; Days: number; UTC: string; Provider: string; Region: string; Account: string; Bucket: string; Access: string; Secret: string }
type Point = { ID: string; At: string; Legacy: boolean; Remote: boolean; Copy: string; Destination: string }
type Snapshot = { Copies?: Record<string, string>; Policy: Policy; Points: Point[] | null; Busy: string; Message: string }
type Command = { Action: 'save' | 'backup' | 'restore' | 'remote'; Policy?: Policy; ID?: string }
export function useRecovery(id: string, enabled: boolean) {
  const url = '/api/recovery/' + encodeURIComponent(id)
  const client = useQueryClient()
  const query = useQuery({ enabled, queryKey: [url], queryFn: () => apiFetch<Snapshot | null>(url), retry: false,
    refetchInterval: q => q.state.data?.Busy ? 1500 : 30000 })
  const change = useMutation({ mutationFn: (body: Command) => apiFetch<Snapshot>(url, { method: 'POST', body: JSON.stringify(body) }),
    retry: false, onSuccess: value => client.setQueryData([url], value) })
  return { query, change, busy: change.isPending || !!query.data?.Busy }
}

export function Recovery({ model }: { model: ReturnType<typeof useRecovery> }) {
  const { query, change, busy } = model
  const [cloudID, setCloudID] = useState('')
  const [draft, edit] = useState<Policy>()
  const [target, select] = useState<Command>()
  const data = query.data
  if (query.isError) return <p role="alert">Recovery worker unavailable. <Button variant="outline" onClick={() => void query.refetch()}>Retry</Button></p>
  if (!data?.Policy) return <p role="status">Loading recovery policy…</p>
  const p = draft ?? data.Policy
  const field = (key: 'Region' | 'Account' | 'Bucket' | 'Access' | 'Secret', label: string) =>
    <label>{label}<Input type={key === 'Secret' ? 'password' : 'text'} autoComplete="off" value={p[key]}
      onChange={e => edit({ ...p, [key]: e.target.value })} /></label>
  return <>
    <Card>
      <CardHeader><CardTitle><h2>Schedule & retention</h2></CardTitle></CardHeader>
      <CardContent className="space-y-4 [&_label>input:not([type=checkbox])]:mt-2">
        <fieldset disabled={busy} className="grid items-end gap-4 sm:grid-cols-2 lg:grid-cols-4">
          <label className="flex items-center gap-2 py-2"><input type="checkbox" checked={p.Enabled} onChange={e => edit({ ...p, Enabled: e.target.checked })}/>Daily backup</label>
          <label>Time (UTC)<Input type="time" value={p.UTC} onChange={e => edit({ ...p, UTC: e.target.value })}/></label>
          <label>Retention (days)<Input type="number" min={1} max={3650} value={p.Days} onChange={e => edit({ ...p, Days: Number(e.target.value) })}/></label>
          <label>Destination<select className="mt-2 block h-9 w-full rounded-md border border-input bg-background px-3" value={p.Provider}
            onChange={e => edit({ ...p, Provider: e.target.value, Region: '', Account: '', Access: '', Secret: '', Bucket: '' })}>
            {['Local','R2','S3','OSS'].map(x => <option key={x}>{x}</option>)}</select></label>
          {p.Provider !== 'Local' && <>
            {p.Provider === 'R2' ? field('Account', 'Cloudflare account ID') : field('Region', 'Region')}
            {field('Bucket','Bucket')}{field('Access','Access key ID')}{field('Secret','Secret access key')}
          </>}
        </fieldset>
        <p className="text-muted-foreground">After a successful backup, expired managed copies are removed. The newest copy and imported backups are kept. Off-site copies are encrypted. Leave both keys empty to keep credentials for the same destination.</p>
        <Button disabled={busy || !draft} onClick={() => change.mutate({ Action: 'save', Policy: p }, { onSuccess: () => edit(undefined) })}>Save policy</Button>
      </CardContent>
    </Card>
    {change.error && <p role="alert">{change.error.message}</p>}
    <Card>
      <CardHeader><CardTitle><h2>Backup history</h2></CardTitle></CardHeader>
      <CardContent className="space-y-3 [&_label>input:not([type=checkbox])]:mt-2">
        {data.Policy.Provider !== 'Local' && <details><summary>Recover by cloud backup ID</summary>
          <div className="mt-3 flex flex-col gap-2 sm:flex-row"><Input aria-label="Cloud backup ID" placeholder="32-character backup ID" value={cloudID} onChange={e => setCloudID(e.target.value.trim())}/>
          <Button variant="outline" disabled={busy || !/^[a-f0-9]{32}$/.test(cloudID)} onClick={() => select({ Action: 'remote', ID: cloudID })}>Recover by ID</Button></div>
        </details>}
        <p role="status">{data.Busy ? 'In progress · ' + data.Busy : data.Message}</p>
        {Object.entries(data.Copies ?? {}).filter(([id]) => !data.Points?.some(row => row.ID === id)).map(([id,copy]) => <p key={id}>Recovered in /vault/{copy}</p>)}
        {!data.Points?.length && <p>No backups yet</p>}
        {data.Points?.map(row => <div key={row.ID} className="flex flex-wrap items-center gap-3 border-t pt-3">
          <div className="mr-auto"><p>{new Date(row.At).toLocaleString()} · Verified · {row.Legacy ? 'Imported' : row.Remote ? row.Destination.split('/')[0] : 'Local'}</p>
            <code className="text-xs text-muted-foreground">{row.ID}</code>
            {row.Copy && <p>Recovered in /vault/{row.Copy}</p>}</div>
          {row.Remote && row.Destination === [data.Policy.Provider,data.Policy.Account,data.Policy.Region,data.Policy.Bucket].join('/') && <Button variant="outline" disabled={busy} onClick={() => select({ Action: 'remote', ID: row.ID })}>Restore from cloud</Button>}
          <Button variant="outline" disabled={busy} onClick={() => select({ Action: 'restore', ID: row.ID })}>Restore</Button>
        </div>)}
      </CardContent>
    </Card>
    <AlertDialog open={!!target} onOpenChange={v => { if (!v) select(undefined) }}>
      <AlertDialogContent><AlertDialogHeader><AlertDialogTitle>Restore to an isolated copy?</AlertDialogTitle>
        <AlertDialogDescription>Restore {target?.ID} from {target?.Action === 'remote' ? 'object storage' : 'local storage'} into a new PostgreSQL data directory. The server starts for verification and then stops. Your live database stays online and unchanged.</AlertDialogDescription>
      </AlertDialogHeader><AlertDialogFooter><AlertDialogCancel>Cancel</AlertDialogCancel>
        <AlertDialogAction disabled={busy} onClick={() => { if (target) change.mutate(target) }}>Restore copy</AlertDialogAction>
      </AlertDialogFooter></AlertDialogContent>
    </AlertDialog>
  </>
}
