import { useQuery, useQueryClient } from '@tanstack/react-query'
import { useState, type FormEvent } from 'react'
import { apiFetch, APIError } from '@/api/client'
import type { CloudState } from '../aliyun/AliyunPage'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardContent, CardHeader, CardTitle, CardDescription } from '@/components/ui/card'
import { Input } from '@/components/ui/input'

const endpoint = '/api/host/ssh-deploy'
const key = ['ssh-deploy']
const labels = {
  planned:'Plan ready', installing:'Installing', installed:'Installed', checking:'Checking health',
  failed:'Failed', unhealthy:'Unhealthy',
}
type Server = {
  name:string; host:string; port:number; user:string; origin:string; fingerprint:string; phase:keyof typeof labels
  approval?:string; expires?:number; cluster?:string; error?:string
}
type Inventory = { busy:boolean; ready:boolean; projects:Server[]; error?:string }
type Host = {host:string; port:number}
type Review = Host & {fingerprint:string}
function address(form:HTMLFormElement):Host {
  const fields = new FormData(form)
  return {host:String(fields.get('host')).trim(),port:Number(fields.get('port'))}
}

export function Credentials({ storage, hint }: {storage:boolean;hint?:string}) {
  const [custom,setCustom] = useState(false)
  return <>
    <label className="grid gap-1.5">SSH private key
      <input type="file" name="privateKey" className="rounded-md border border-input px-3 py-2 text-sm" />
      <span className="text-muted-foreground">{hint ?? 'Select an unencrypted deployment key for this request. Manager does not save the key.'}</span>
    </label>
    {storage && <>
      <label className="flex items-center gap-2">
        <input type="checkbox" checked={custom} onChange={e=>setCustom(e.target.checked)} />Enter S3 settings instead of using the project configuration on Manager
      </label>
      {custom && <div className="grid gap-3 sm:grid-cols-2">
        <label>Storage endpoint<Input type="url" required name="endpoint" placeholder="https://oss-cn-hangzhou.aliyuncs.com" /></label>
        <label>Bucket<Input required name="bucket" /></label>
        <label>Storage region<Input required name="region" /></label>
        <label>Access key ID<Input required name="accessKeyId" autoComplete="off" /></label>
        <label>Secret access key<Input type="password" required name="secretAccessKey" autoComplete="new-password" /></label>
      </div>}
    </>}
  </>
}

export async function readKey(form:HTMLFormElement, field='privateKey') {
  const input=form.elements.namedItem(field)
  const file=input instanceof HTMLInputElement && input.files?.[0]
  if (!(file instanceof File) || !file.size || file.size>=32768) throw new APIError(400, 'INVALID_KEY_FILE', 'Select a private key file under 32 KiB.')
  return new Promise<string>((resolve,reject)=>{
    const reader=new FileReader()
    reader.onload=()=>resolve(String(reader.result))
    reader.onerror=()=>reject(reader.error)
    reader.readAsText(file)
  })
}

export function SSHDeploy({adding, close, cloud}:{adding:boolean;close:()=>void;cloud:boolean}) {
  // Observe the inventory already loaded by CloudInventory without probing RAM independently.
  const inventory=useQuery<CloudState>({queryKey:['host-aliyun'],enabled:false,gcTime:0,queryFn:({signal})=>apiFetch<CloudState>('/api/host/aliyun',{signal})})
  const hosts=cloud && inventory.isSuccess && inventory.data.connected ? inventory.data.hosts?.filter(h=>h.ip) : undefined
  const [ip,setIP]=useState('')
  const [ecs,setECS]=useState('')

  const client=useQueryClient()
  const state=useQuery({
    queryKey:key, gcTime:0, retry:false,
    queryFn:({signal})=>apiFetch<Inventory>(endpoint,{signal}),
    refetchInterval:q=>q.state.data?.busy ? 2500 : 15000,
  })
  const [pending,setPending]=useState('')
  const [error,setError]=useState('')
  const [review,setReview]=useState<Review>()
  const data=state.data
  const blocked=!!pending || !!data?.busy || state.isError
  const cancel=()=>{setReview(undefined);setError('');setIP('');setECS('');close()}
  async function scan(form:HTMLFormElement) {
    if (blocked) return
    const target=address(form)
    setReview(undefined)
    setError('')
    setPending('fingerprint')
    try {
      const result=await apiFetch<{fingerprint:string}>(endpoint,{method:'POST',body:JSON.stringify({action:'fingerprint',...target})})
      if (!/^SHA256:[a-zA-Z0-9+/]{43}$/.test(result.fingerprint)) throw new Error('Unexpected fingerprint')
      setReview({...target,fingerprint:result.fingerprint})
    } catch (e) {
      setError(e instanceof APIError ? e.message : 'Unable to read the SSH fingerprint. Check the address and port.')
    } finally {setPending('')}
  }
  // Never keep private key material or S3 credentials in mutation history or query data.
  async function submit(event:FormEvent<HTMLFormElement>,server?:Server) {
    event.preventDefault()
    if (blocked) return
    const form=event.currentTarget
    const fields=new FormData(form)
    const action=!server?'plan':server.phase==='planned'?'apply':'inspect'
    const field=(name:string)=>String(fields.get(name)??'').trim()
    const target=address(form)
    if (!server && (!review || target.host!==review.host || target.port!==review.port)) {
      setError('Check and verify this host fingerprint first.')
      return
    }
    if (action==='apply' && (!server?.approval || !server.expires || server.expires*1000<=Date.now() || !data?.ready)) {
      setError('Preview a fresh plan and check the offline package before deployment.')
      return
    }
    setPending(action)
    setError('')
    try {
      const params=server ? {name:server.name,...(action==='apply'?{approval:server.approval}:{})} :
        {...target,name:field('name'),user:field('user'),origin:field('origin'),fingerprint:review?.fingerprint}
      const s3=fields.has('endpoint') ? Object.fromEntries(['endpoint','bucket','region','accessKeyId','secretAccessKey'].map(k=>[k,field(k)])) : undefined
      const privateKey=await readKey(form)
      const result=await apiFetch<Inventory>(endpoint,{method:'POST',body:JSON.stringify({action,...params,privateKey,s3})})
      await client.cancelQueries({queryKey:key})
      client.setQueryData(key,result)
      form.reset()
      if (!server) cancel()
    } catch(e) {
      setError(e instanceof APIError ? e.message : 'Request unconfirmed. Check the server status and select a valid private key before retrying.')
    } finally {
      for (const name of ['privateKey','accessKeyId','secretAccessKey']) {
        const input=form.elements.namedItem(name)
        if (input instanceof HTMLInputElement) input.value=''
      }
      setPending('')
      void state.refetch()
    }
  }
  return <>
    {state.isPending && <p role="status">Loading SSH deployments…</p>}
    {state.isError && <p role="alert">SSH deployment service unavailable. <Button variant="outline" onClick={()=>state.refetch()}>Retry</Button></p>}
    {(error || data?.error) && <p role="alert">{error || data?.error}</p>}
    {pending && <p role="status">{pending==='plan'?'Checking the remote server…':pending==='fingerprint'?'Reading host fingerprint…':'Submitting request…'}</p>}
    {data && !data.ready && <p className="text-sm text-muted-foreground">The offline package is missing on Manager. You can preview plans, but deployment is disabled.</p>}
    {adding && data && <Card>
      <CardHeader><CardTitle>Deploy project via SSH</CardTitle>
        <CardDescription>Preview a single-server installation on a clean x86-64 Ubuntu host with at least 3 GiB of RAM and 20 GiB free on /opt. Use root or a user with passwordless sudo.</CardDescription>
      </CardHeader>
      <CardContent>
        <form autoComplete="off" onSubmit={e=>void submit(e)}>
          <fieldset disabled={blocked} className="space-y-4 text-sm">
            {!!hosts?.length && <div className="space-y-1.5">
              <label className="grid gap-1.5">Existing ECS (optional)
                <select className="h-[34px] min-w-0 rounded-md border border-input bg-background px-2" value={ecs} onChange={e=>{
                  const selected=hosts.find(h=>h.id===e.target.value)
                  setECS(selected?.id ?? '')
                  setIP(selected?.ip ?? '')
                  setReview(undefined)
                  setError('')
                }}>
                  <option value="">Enter an address manually</option>
                  {hosts.map(h=><option key={h.id} value={h.id}>{h.name} · {h.id} · {h.zone} · {h.ip}</option>)}
                </select>
              </label>
              <p className="text-muted-foreground">This fills in the private IP only. Installation uses SSH authorization and requires no cloud write permissions.</p>
            </div>}
            <div className="grid gap-3 sm:grid-cols-3" onChange={()=>setReview(undefined)}>
              <label>Server IPv4<Input name="host" value={ip} onChange={e=>{setIP(e.target.value);setECS('')}} required placeholder="10.0.0.12" /></label>
              <label>SSH port<Input name="port" type="number" min={1} max={65535} required defaultValue={22} /></label>
              <label>SSH user<Input name="user" required defaultValue="root" /></label>
            </div>
            <Button type="button" variant="outline" onClick={e=>{if(e.currentTarget.form) void scan(e.currentTarget.form)}}>Check fingerprint</Button>
            {review && <div className="space-y-2 rounded-md border bg-muted/30 p-3">
              <p className="font-mono">{review.fingerprint}</p>
              <p>Compare with <code>ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub</code> in a trusted server console.</p>
              <label className="flex items-center gap-2"><input type="checkbox" required />I verified this Ed25519 fingerprint independently on {review.host}:{review.port}.</label>
            </div>}
            <div className="grid gap-3 sm:grid-cols-2">
              <label>Project name<Input name="name" required pattern="[a-z][a-z0-9\-]{0,18}[a-z0-9]" placeholder="shop" /></label>
              <label>HTTPS origin<Input name="origin" type="url" required placeholder="https://shop.example.com" /></label>
            </div>
            <Credentials storage />
            <div className="flex gap-2"><Button type="submit" disabled={!review}>Preview installation</Button><Button type="button" variant="outline" onClick={cancel}>Cancel</Button></div>
          </fieldset>
        </form>
      </CardContent>
    </Card>}
    {data?.projects?.map(p=>{
      const planned=p.phase==='planned'
      const expired=planned && (!p.approval || !p.expires || p.expires*1000<=Date.now())
      return <Card key={p.name+':'+p.phase+':'+p.approval}>
        <CardHeader><CardTitle className="flex flex-wrap items-center justify-between gap-2">{p.name}
          <Badge variant="outline">{expired?'Plan expired':labels[p.phase]}</Badge>
        </CardTitle><CardDescription>SSH · {p.user}@{p.host}:{p.port} · {p.origin}</CardDescription></CardHeader>
        <CardContent className="space-y-3 text-sm">
          <p className="font-mono">{p.fingerprint}</p>
          {p.error && <p role="alert">{p.error}</p>}
          {expired && <p>Use Deploy via SSH to preview a fresh installation plan.</p>}
          {planned && !expired && <p>Plan expires at {new Date(p.expires!*1000).toLocaleString()}. Use the same key and storage settings as the preview.</p>}
          {!expired && (planned || p.phase==='installed' || p.phase==='unhealthy') && <form autoComplete="off" onSubmit={e=>void submit(e,p)}>
            <fieldset className="space-y-3" disabled={blocked}>
              <Credentials storage={planned} />
              {planned && <label className="flex items-center gap-2"><input type="checkbox" required />Install K3s and Supabase on {p.host} for {p.name}.</label>}
              <Button variant={planned?'default':'outline'} disabled={planned && (!data.ready || !p.approval)} type="submit">{planned?'Deploy':'Check health'}</Button>
            </fieldset>
          </form>}
        </CardContent>
      </Card>
    })}
  </>
}
