import { useState, type FormEvent } from 'react'
import { useQueryClient } from '@tanstack/react-query'
import { Check, Network } from 'lucide-react'
import { APIError, apiFetch } from '@/api/client'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { projectServersEndpoint, type ProjectServersState, type useProjectServers } from './AddServer'
import { readKey } from './SSHDeploy'
import { serverCandidates, useCloudInventory } from './serverCandidates'
import { roleEnabled } from './StarterRoles'

const labels = { mixed:'Mixed node', witness:'Witness' }
type Role = keyof typeof labels
type Target = { role: Role; host: string; port: number; user: string; fingerprint: string }
type Plan = { approval: string; expires: number; targets: Target[] }
type Props = { state: ReturnType<typeof useProjectServers>; projectId: string; cloud?: boolean }

export function setupRoles({starter, ssh}: ProjectServersState): Role[] {
  if (ssh && starter?.phase === 'single' && roleEnabled('mixed', starter)) return ['mixed','witness']
  if (ssh && starter?.phase === 'awaiting-witness' && roleEnabled('witness', starter)) return ['witness']
  return []
}

export function ElasticHASetup(props: Props) {
  const [open,setOpen] = useState(false)
  const [pending,setPending] = useState(false)
  const data = props.state.data
  if (!data) return null
  const roles = setupRoles(data)
  const entry = data.starter?.entry
  const mixedReady = data.nodes.some(n=>n.name===data.starter?.standby && n.ready && n.role==='mixed')
  const reason = roles.length===1 && !mixedReady ? 'A ready mixed node is required for private ingress.' :
    entry?.phase === 'blocked' ? entry.message || 'Configure the HTTPS certificate and ingress binding first.' :
    data.plan && data.plan.expires*1000>Date.now() ? 'An individual server plan is pending. Finish it in Add Server or wait for it to expire.' : ''
  const disabled = props.state.isError || data.busy || !!data.resumeUID || !!reason || data.phase === 'joining'
  return <section aria-label="Standard Elastic HA" className="flex flex-wrap items-center gap-3 rounded-lg border p-4">
    <span className="cc-icon"><Network/></span>
    <div className="min-w-0 flex-1 basis-60 space-y-1 text-xs text-muted-foreground">
      <h2 className="text-sm font-medium text-foreground">Standard Elastic HA</h2>
      <p>{reason || (roles.length === 2 ? 'Add a synchronous standby with app replicas and an independent witness.' :
        'Keep the synchronized standby and add an independent witness for automatic failover.')}</p>
    </div>
    <Dialog open={open} onOpenChange={value=>{if(!pending)setOpen(value)}}>
      <Button size="sm" variant="outline" disabled={disabled} onClick={()=>setOpen(true)}>Set up Elastic HA</Button>
      <DialogContent className="cc-modal sm:max-w-lg">
        <DialogHeader className="pr-6">
          <DialogTitle>Set up Elastic HA</DialogTitle>
          <DialogDescription>Use existing servers only. No instances will be purchased.</DialogDescription>
        </DialogHeader>
        {open && <SetupForm {...props} key={JSON.stringify([data.cluster,data.starter?.primary,data.starter?.standby,roles])}
          roles={roles} disabled={disabled} pending={pending} setPending={setPending} close={()=>setOpen(false)}/>}
      </DialogContent>
    </Dialog>
  </section>
}

function SetupForm({state,projectId,cloud,roles,disabled,pending,setPending,close}: Props & {
  roles: Role[]; disabled: boolean; pending: boolean; setPending: (pending:boolean)=>void; close: ()=>void
}) {
  const inventory = useCloudInventory(!!cloud)
  const rows = cloud && !inventory.isError ? serverCandidates(inventory.data,state) : []
  const [selection,select] = useState<Partial<Record<Role,string>>>({})
  const [verified,verify] = useState<Target[]>()
  const [plan,review] = useState<Plan>()
  const [notice,setNotice] = useState<string>()
  const [error,setError] = useState('')
  const client = useQueryClient()
  const stage = plan ? 2 : verified ? 1 : 0
  const stale = roles.some(role=>selection[role] && !rows.some(({host,reason})=>!reason && host.id+'/'+host.ip===selection[role]))
  const post = (command:object)=>apiFetch<ProjectServersState & {haPlan?:Plan}>(projectServersEndpoint(projectId),{
    method:'POST', body:JSON.stringify(command),
  })
  function back() { review(undefined); verify(undefined); setError('') }

  async function submit(event:FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (pending || disabled || stale) return
    const form = event.currentTarget
    setPending(true)
    setError('')
    try {
      if (!verified) {
        const fields = new FormData(form)
        const servers = roles.map(role=>({role,host:String(fields.get(role+'Host')).trim(),
          user:String(fields.get(role+'User')).trim(),port:Number(fields.get(role+'Port'))}))
        if (new Set(servers.map(t=>t.host)).size!==servers.length || servers.some(t=>state.data?.nodes.some(n=>n.ip===t.host)))
          throw new APIError(400,'DUPLICATE','Use a different server for each role, outside the current cluster.')
        const pins:Target[] = []
        for (const server of servers) {
          const {fingerprint} = await post({action:'fingerprint',host:server.host,port:server.port})
          if (!fingerprint || !/^SHA256:[a-zA-Z0-9+/]{43}$/.test(fingerprint)) throw new Error()
          if (pins.some(pin=>pin.fingerprint===fingerprint))
            throw new APIError(409,'DUPLICATE_KEY','Both servers returned the same host fingerprint. Check their SSH identities before continuing.')
          pins.push({...server,fingerprint})
        }
        verify(pins)
        return
      }
      if (plan && plan.expires*1000<=Date.now()) {
        review(undefined)
        throw new APIError(409,'STALE','Plan expired. Preview a fresh plan.')
      }
      // Only the native file inputs persist across preview and confirmation.
      const targets = await Promise.all(verified.map(async target=>{
        const privateKey = (await readKey(form,target.role+'Key')).trim().replace(/\r\n?/g,'\n')
        if (privateKey.length<=64 || !/^-----BEGIN (?:OPENSSH |RSA |EC |DSA )?PRIVATE KEY-----\n/.test(privateKey) ||
          /Proc-Type: 4,ENCRYPTED/.test(privateKey))
          throw new APIError(400,'INVALID_KEY_FILE','Select an unencrypted private key for '+labels[target.role]+'.')
        return {...target,privateKey}
      }))
      const result = await post(plan ? {action:'haApply',approval:plan.approval,targets} : {action:'haPlan',targets})
      if (result.cluster!==state.data?.cluster || !Array.isArray(result.nodes)) throw new Error()
      if (!plan) {
        const preview = result.haPlan
        if (!preview?.approval || !(preview.expires*1000>Date.now()) || preview.targets?.length!==verified.length ||
          verified.some(({role,host,port,user,fingerprint},i)=>{
            const t=preview.targets[i]
            return t.role!==role || t.host!==host || t.port!==port || t.user!==user || t.fingerprint!==fingerprint
          })) throw new APIError(409,'STALE','The plan changed or expired. Check the server identities again.')
        review({approval:preview.approval,expires:preview.expires,targets:verified})
        setNotice(result.progress)
        return
      }
      if (!['joining','joined','failed'].includes(result.phase ?? '')) throw new Error()
      const queryKey=['project-servers',projectId]
      await client.cancelQueries({queryKey})
      client.setQueryData(queryKey,result)
      close()
    } catch (e) {
      if (plan) back()
      else for (const role of roles) {
        const file = form.elements.namedItem(role+'Key')
        if (file instanceof HTMLInputElement) file.value = ''
      }
      setError(e instanceof APIError ? e.message : 'Request not confirmed. Check cluster status before retrying.')
      void state.refetch()
    } finally { setPending(false) }
  }
  return <form className="grid min-w-0 gap-5" onSubmit={submit} autoComplete="off">
    <ol className="cc-steps" aria-label="Setup progress">
      {['Servers','Verify','Review'].map((step,i)=><li key={step} aria-current={i===stage?'step':undefined} data-done={i<stage}>
        <span>{i<stage?<Check size={13}/>:i+1}</span>{step}
      </li>)}
    </ol>
    <fieldset className="cc-body" disabled={pending || disabled}>
      {!verified && <p className="text-muted-foreground">Use dedicated Ubuntu x86_64 servers with private SSH access as root.</p>}
      {cloud && !verified && (inventory.isError || inventory.data?.inventoryError) &&
        <p role="alert">Server inventory unavailable. Use Manual SSH to continue.</p>}
      {roles.map((role,i)=>{
        const current = selection[role]
        const host = rows.find(r=>r.host.id+'/'+r.host.ip===current)?.host
        const pin = verified?.[i]
        return <div key={role} className="grid min-w-0 gap-3">
          <strong>{labels[role]} · {role==='mixed'?'Database & apps':'Quorum & private ingress'}</strong>
          {!pin ? <>
            {cloud && <label className="cc-field">Server
              <select className="h-9 min-w-0 w-full rounded-md border border-input bg-background px-2" value={current ?? ''}
                onChange={e=>select({...selection,[role]:e.target.value})}>
                <option value="">Manual SSH</option>
                {rows.map(({host:h,reason})=><option key={h.id} value={h.id+'/'+h.ip} disabled={!!reason}>
                  {h.name || h.id} · {h.ip}{reason && ' · '+reason}
                </option>)}
              </select>
            </label>}
            <div className="cc-host">
              <label>Server IPv4<Input key={current} name={role+'Host'} required defaultValue={host?.ip} readOnly={!!host} placeholder="10.0.0.12"/></label>
              <label>SSH port<Input name={role+'Port'} type="number" required min={1} max={65535} defaultValue={22}/></label>
              <label>SSH user<Input required name={role+'User'} defaultValue="root" readOnly/></label>
            </div>
          </> : <>
            <div className="cc-summary"><code>{pin.user}@{pin.host}:{pin.port}</code><code>{pin.fingerprint}</code></div>
            <div hidden={!!plan}>
              <label className="cc-field">SSH private key · {labels[role]}<Input name={role+'Key'} type="file"/></label>
            </div>
          </>}
        </div>
      })}
      {verified && !plan && <>
        <div className="cc-summary">Compare each Ed25519 fingerprint in a trusted console. Select unencrypted keys for preview and deployment.
          <code>ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub</code></div>
        <label className="cc-confirm"><input type="checkbox" required/>I verified the fingerprint of each server.</label>
      </>}
      {plan && <div className="cc-summary"><strong>Deployment order</strong>
        <p>{roles.length===2?'Join the mixed node and verify synchronous replication. ':'Verify the existing standby. '}
          Join the witness, verify automatic failover and deploy private ingress. Public routing stays unchanged.</p>
        {notice && <p>{notice}</p>}
      </div>}
      {(error || stale || disabled) && <p role="alert" className="text-destructive">{disabled?'Cluster unavailable or busy.':stale?'Selected server unavailable. Choose another server.':error}</p>}
    </fieldset>
    <DialogFooter>
      <Button variant="outline" type="button" disabled={pending} onClick={verified?back:close}>{verified?'Change servers':'Cancel'}</Button>
      <Button type="submit" disabled={pending || disabled || stale}>{pending?'Checking…':plan?'Deploy Elastic HA':verified?'Preview plan':'Check fingerprints'}</Button>
    </DialogFooter>
  </form>
}
