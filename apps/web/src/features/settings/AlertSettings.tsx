import { useState, type FormEvent } from 'react'
import { useQuery } from '@tanstack/react-query'
import { apiFetch } from '../../api/client'
import { Card, CardAction, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Button } from '../../components/ui/button'
import { Input } from '../../components/ui/input'
import { Alert } from '../../components/ui/alert'

const infra = [
  ['connectionsPct','Database connections used (%)',100],
  ['lagMiB','Replication lag (MiB)',1048576],
  ['diskPct','Free disk below (%)',100],
  ['certificateDays','Certificate days remaining',365],
  ['errorsPct','Gateway errors (%)',100],
  ['backupHours','Maximum backup age (hours)',8760],
] as const
type Policy = { revision: number; latencyMs: number; storageQueue: number; storageJobs?:number; realtimeConnections: number;limits?:Record<(typeof infra)[number][0],number> }
type Delivery = { revision:number; environment:boolean; heartbeat:boolean }
type Settings = { policy: Policy; configured: boolean; readOnly: boolean; pending: number; attempts: number; delivery?:Delivery }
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
    const delivery=action==='configure'||action==='disable'
    if (action !== 'test' && action !== 'save' && !delivery) return
    const policy = { ...data.policy }
    if (action === 'save') for (const [key] of limits) policy[key] = Number(fields.get(key))
    if (action==='save' && policy.storageJobs!=null) policy.storageJobs=Number(fields.get('storageJobs'))
    if (action==='save' && policy.limits) {
      policy.limits={...policy.limits}
      for (const [key] of infra) policy.limits[key]=Number(fields.get(key))
    }
    setBusy(true)
    setNotice('')
    setError('')
    try {
      const destination=action==='configure'?{endpoint:fields.get('endpoint'),key:fields.get('key'),heartbeat:fields.has('heartbeat')}:undefined
      await apiFetch(delivery?'/api/alert-delivery':route, { method: 'POST', body: JSON.stringify({
        action, policy:delivery?undefined:policy,revision:delivery?data.delivery?.revision:undefined,destination,password: fields.get('password'), code: fields.get('code'),
      }) })
      setNotice(delivery?'Webhook settings updated.': action === 'test' ? 'Test queued. Refresh to check delivery.' : 'Alert thresholds saved.')
      await refetch()
    } catch (reason) {
      setError(reason instanceof Error ? reason.message : 'Unable to change alert settings.')
    } finally {
      form.querySelectorAll<HTMLInputElement>('input[type=password],input[name=code]').forEach(field => { field.value = '' })
      setBusy(false)
    }
  }
  return <Card className="mt-4">
    <CardHeader className="max-sm:flex max-sm:flex-col max-sm:gap-3">
      <CardTitle><h2>Cluster alerts</h2></CardTitle>
      <CardAction>
        <Button variant="outline" size="sm" disabled={busy} onClick={() => void refetch()}>Refresh delivery status</Button>
      </CardAction>
    </CardHeader>
    <CardContent className="space-y-4 [&_label>input:not([type=checkbox])]:mt-2">
      {isError && <Alert variant="destructive">Unable to load alert settings.</Alert>}
      {data && <>
        <p>{data.configured ? 'Signed webhook configured' : 'Webhook offline'}
          {' · '}{data.pending} pending · {data.attempts} failed attempts</p>
        <p className="text-muted-foreground">Zero disables an optional business alert. Infrastructure limits must stay positive. These settings only control notifications.</p>
        <p className="text-muted-foreground">Storage queue keeps the existing adapter metric or TCP backlog. Storage jobs ready counts due pg-boss jobs. Enable that alert only when the project runs a supported queue.</p>
        <form key={data.policy.revision} onSubmit={submit}>
          <fieldset disabled={busy || data.readOnly || isError} className="grid gap-4 sm:grid-cols-3">
            {limits.map(([key, label, max]) => <label key={key}>{label}
              <Input name={key} type="number" required min={0} max={max} defaultValue={data.policy[key]} />
            </label>)}
            {data.policy.storageJobs!=null&&<label>Storage jobs ready
              <Input name="storageJobs" type="number" required min={0} max={1000000} defaultValue={data.policy.storageJobs}/>
            </label>}
            {data.policy.limits&&infra.map(([key,label,max])=><label key={key}>{label}
              <Input name={key} type="number" required min={1} max={max} defaultValue={data.policy.limits?.[key]}/>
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
        {data.delivery?.environment&&<p>This destination is managed by the host environment.</p>}
        {data.delivery&&!data.delivery.environment&&!data.readOnly&&<details className="border-t pt-4">
          <summary className="cursor-pointer font-medium">{data.configured?'Replace webhook or rotate signing key':'Configure signed webhook'}</summary>
          <p className="my-3 text-muted-foreground">The URL and key are encrypted and never shown again. Pending events can only be sent to their original destination. Heartbeats require a separate receiver that alerts on silence.</p>
          <form onSubmit={submit} key={data.delivery.revision}>
            <fieldset className="grid gap-4 sm:grid-cols-2" disabled={busy||isError}>
              <label>Public HTTPS endpoint<Input name="endpoint" type="password" autoComplete="new-password" required maxLength={2048}/></label>
              <label>Signing key<Input name="key" type="password" autoComplete="new-password" minLength={32} maxLength={512} required/></label>
              <label className="sm:col-span-2"><input type="checkbox" name="heartbeat" defaultChecked={data.delivery.heartbeat}/> Send a signed heartbeat every minute</label>
              <label>Administrator password<Input name="password" type="password" required autoComplete="current-password"/></label>
              <label>Authenticator code<Input name="code" inputMode="numeric" pattern="[0-9]{6}" required autoComplete="one-time-code"/></label>
              <div className="flex flex-wrap gap-2 sm:col-span-2">
                <Button type="submit" value="configure">Save signed webhook</Button>
                {data.configured&&<Button type="submit" formNoValidate value="disable" variant="outline" disabled={data.pending>0}>Disable webhook</Button>}
              </div>
            </fieldset>
          </form>
        </details>}
        {data.readOnly && <p>Cluster changes are disabled.</p>}
      </>}
      {notice && <p role="status">{notice}</p>}
      {error && <Alert variant="destructive">{error}</Alert>}
    </CardContent>
  </Card>
}
