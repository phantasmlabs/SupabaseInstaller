import { useState, type FormEvent } from 'react'
import { useQuery } from '@tanstack/react-query'
import { apiFetch } from '../../api/client'
import { Button } from '../../components/ui/button'
import { Input } from '../../components/ui/input'
import { Alert } from '../../components/ui/alert'

type Policy = { revision: number; latencyMs: number; storageQueue: number; realtimeConnections: number }
type Settings = { policy: Policy; configured: boolean; readOnly: boolean; pending: number; attempts: number }
const route = '/api/alert-settings'
const limits = [
  ['latencyMs', 'REST latency (ms)', 3600000],
  ['storageQueue', 'Storage queue', 1000000],
  ['realtimeConnections', 'Realtime connections', 10000000],
] as const

export function AlertSettings({ username }: { username: string }) {
  const { data, isError, refetch } = useQuery({
    queryKey: ['alert-settings', username], queryFn: () => apiFetch<Settings>(route),
    gcTime: 0, retry: false, refetchOnWindowFocus: false, refetchOnReconnect: false,
  })
  const [busy, setBusy] = useState(false)
  const [notice, setNotice] = useState('')
  const [error, setError] = useState('')
  async function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (busy || !data) return
    const form = event.currentTarget
    const fields = new FormData(form)
    const action = (event.nativeEvent as SubmitEvent).submitter?.getAttribute('value')
    if (action !== 'test' && action !== 'save') return
    const policy = { ...data.policy }
    if (action === 'save') for (const [key] of limits) policy[key] = Number(fields.get(key))
    setBusy(true)
    setNotice('')
    setError('')
    try {
      await apiFetch(route, { method: 'POST', body: JSON.stringify({
        action, policy, password: fields.get('password'), code: fields.get('code'),
      }) })
      setNotice(action === 'test' ? 'Test queued. Refresh to check delivery.' : 'Alert thresholds saved.')
      await refetch()
    } catch (reason) {
      setError(reason instanceof Error ? reason.message : 'Unable to change alert settings.')
    } finally {
      form.querySelectorAll<HTMLInputElement>('input[name=password],input[name=code]').forEach(field => { field.value = '' })
      setBusy(false)
    }
  }
  return <section className="my-5 space-y-4 rounded-xl border p-5 text-sm">
    <div className="flex items-center justify-between">
      <h2 className="font-semibold">Cluster alerts</h2>
      <Button variant="outline" size="sm" disabled={busy} onClick={() => void refetch()}>Refresh delivery status</Button>
    </div>
    {isError && <Alert variant="destructive">Unable to load alert settings.</Alert>}
    {data && <>
      <p>{data.configured ? 'Signed webhook configured' : 'Webhook offline · Configure the endpoint and signing key on the Manager host.'}
        {' · '}{data.pending} pending · {data.attempts} failed attempts</p>
      <p className="text-muted-foreground">Alert at or above each limit. Zero disables that optional alert. Safety alerts remain active.</p>
      <form key={data.policy.revision} onSubmit={submit}>
        <fieldset disabled={busy || data.readOnly || isError} className="grid gap-4 sm:grid-cols-3">
          {limits.map(([key, label, max]) => <label key={key}>{label}
            <Input name={key} type="number" required min={0} max={max} defaultValue={data.policy[key]} />
          </label>)}
          {!data.readOnly && <>
            <label>Your current password<Input required name="password" type="password" autoComplete="current-password" /></label>
            <label>Fresh authenticator code<Input required name="code" inputMode="numeric" pattern="[0-9]{6}" autoComplete="one-time-code" /></label>
            <div className="flex flex-wrap gap-2 sm:col-span-3">
              <Button type="submit" value="save">Save thresholds</Button>
              {data.configured && <Button type="submit" variant="outline" value="test">Send test notification</Button>}
            </div>
          </>}
        </fieldset>
      </form>
      {data.readOnly && <p>Cluster changes are disabled.</p>}
    </>}
    {notice && <p role="status">{notice}</p>}
    {error && <Alert variant="destructive">{error}</Alert>}
  </section>
}
