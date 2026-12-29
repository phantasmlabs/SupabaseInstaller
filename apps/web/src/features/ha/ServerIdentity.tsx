import { DatabaseStartup } from './DatabaseStartup'
import { Archive, Download, RefreshCw, Server } from 'lucide-react'
import { useId, useState } from 'react'
import { Alert, AlertDescription, AlertTitle } from '@/components/ui/alert'
import {
  AlertDialog, AlertDialogAction, AlertDialogCancel, AlertDialogContent, AlertDialogDescription,
  AlertDialogFooter, AlertDialogHeader, AlertDialogTitle,
} from '@/components/ui/alert-dialog'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Spinner } from '@/components/ui/spinner'
import { downloadJSON } from './PlanDetails'
import { FunctionVersions } from './FunctionVersions'
import { DCSPanel } from './DCSPanel'
import { ServerFilesPanel } from './ServerFilesPanel'
import type { HAAllocation, HAServer } from './types'
import { validSlug, type useServers } from './useServers'

const hint = 'text-[13px] leading-5 text-muted-foreground'

export function ServerIdentity({ item, server, servers, disabled: locked, now }: {
  item: HAAllocation; server?: HAServer; servers: ReturnType<typeof useServers>; disabled: boolean; now: number
}) {
  const [confirmation, setConfirmation] = useState<string>()
  const { provision } = servers
  const current = provision.variables?.id === item.id
  const [starting, setStarting] = useState(false)
  const disabled = locked || starting
  const [draft, setDraft] = useState('')
  const [open, setOpen] = useState(false)
  const id = useId()
  const { prepare, verify, retire, trust, workspaces } = servers
  const certificates = trust.list.data?.find(t => t.serverId === item.id)
  const workspace = workspaces.list.data?.find(t => t.serverId === item.id)
  const run = servers.dcs.list.data?.find(r => r.serverId === item.id)
  const paired = certificates?.state === 'installed' && workspace?.state === 'ready'
  const hold = servers.holds?.[item.id]
  const heldRun = servers.maintenanceRuns?.[item.id]
  const stopped = hold && heldRun && servers.dcs.list.isSuccess && Array.isArray(servers.dcs.list.data) &&
    !run && !servers.shutdowns?.[item.id] && !servers.runtimeCleanups?.[item.id] && !servers.dataPurges?.[item.id]
    ? { hold, run: heldRun } : undefined
  const pinned = paired && (servers.dcs.list.isError || !!run)
  const retirementBlocked = !trust.ready || !!certificates || !workspaces.ready || !!workspace
  const host = item.plan.ingress.httpHost
  const slug = server?.slug ?? draft
  const valid = validSlug(slug)
  const checked = server && verify.variables?.server.id === server.id &&
    verify.variables.server.manifestSha256 === server.manifestSha256
  const submitting = prepare.isPending && prepare.variables.item.id === item.id
  const retiring = retire.isPending && retire.variables === item.id

  function confirm() {
    setOpen(false)
    verify.reset()
    if (server) {
      prepare.reset()
      retire.mutate(server.id)
    } else {
      retire.reset()
      prepare.mutate({ item, slug })
    }
  }

  return <section className="min-w-0 space-y-3 border-t pt-3" aria-label="Server identity">
    <div className="flex flex-wrap items-center gap-2">
      <h4 className="font-medium">Server identity</h4>
      {server && <Badge variant={server.state === 'prepared' ? 'secondary' : 'outline'}>
        {server.state === 'prepared' ? 'Prepared' : 'Retired'}
      </Badge>}
    </div>
    {server ? <>
      <p className={hint}>Slug <strong>{slug}</strong> · HTTP host <code>{host}</code> · Generation {server.generation}</p>
      <p className={hint}>Manifest SHA-256 <code className="break-all">{server.manifestSha256}</code></p>
      {server.state === 'retired' ?
        <p className={hint}>The manifest and project keys are permanently invalid. This allocation cannot prepare another server. Release the allocation to free the slug, HTTP host, ports and capacity.</p> :
        <>
          <p className={hint}>Prepared <time dateTime={server.createdAt}>{new Date(server.createdAt).toLocaleString()}</time>.
            {' '}Downloads exclude project keys. Retire this identity before releasing the allocation.</p>
          <div className="flex flex-wrap gap-2">
            <Button variant="outline" size="sm" disabled={disabled} onClick={() => downloadJSON(server, 'server-' + slug + '-manifest.json')}>
              <Download />Download manifest
            </Button>
            <Button variant="outline" size="sm" disabled={disabled} onClick={() => verify.mutate({ item, server })}>
              {checked && verify.isPending ? <Spinner /> : <RefreshCw />}Recheck server
            </Button>
            <Button variant="destructive" size="sm" disabled={disabled || retirementBlocked} onClick={() => setOpen(true)}>
              {retiring ? <Spinner /> : <Archive />}Retire server
            </Button>
          </div>
          {checked && verify.isSuccess && !disabled && <p className={hint} role="status">
            Server manifest verified at {new Date(verify.data).toLocaleTimeString()}.
          </p>}
          {checked && verify.isError && <Alert variant="destructive">
            <AlertTitle>Server check failed</AlertTitle><AlertDescription>{verify.error.message}</AlertDescription>
          </Alert>}
          {!item.plan.sourceProjectId && <DatabaseStartup setStarting={setStarting} server={server} item={item} servers={servers} disabled={disabled} />}
          <FunctionVersions key={server.id} serverId={server.id} disabled={disabled || servers.standbys.apps.action.isPending} />
          <ServerFilesPanel key={'workspace-' + (workspace?.id ?? '')} server={server} record={workspace}
            files={workspaces} disabled={disabled || pinned} confirmingRun={paired && servers.dcs.list.isPending} now={now} />
          <ServerFilesPanel key={'trust-' + (certificates?.id ?? '')} server={server} record={certificates}
            files={trust} stopped={stopped} disabled={disabled || pinned} confirmingRun={paired && servers.dcs.list.isPending} now={now} />
          {paired && 'expiresAt' in certificates && !('expiresAt' in workspace) &&
            <DCSPanel key={certificates.id + workspace.id + (run?.id ?? '')}
              server={server} trust={certificates} workspace={workspace} run={run} dcs={servers.dcs} seeds={servers.seeds}
              primaries={servers.primaries} standbys={servers.standbys} strict={item.plan.replication === 'strict_sync'}
              disabled={disabled || !trust.ready || !workspaces.ready} now={now} />}
        </>}
    </> : <>
      <p className={hint}>Manager checks all three Agents and reserves the slug and HTTP host <code>{host}</code>.
        {' '}It saves a startup manifest and keeps new project keys encrypted locally. No project starts and no data moves.</p>
      <div className="flex flex-wrap items-end gap-3">
        <div className="min-w-0 flex-[1_1_14rem] space-y-1.5 sm:max-w-xs">
          <Label htmlFor={id}>Server slug</Label>
          <Input id={id} name="slug" placeholder="example-server" autoCapitalize="none" autoComplete="off" spellCheck={false}
            value={draft} onChange={e => setDraft(e.target.value)} disabled={disabled}
            aria-invalid={!!draft && !valid} aria-describedby={id + '-hint'} />
        </div>
        <Button disabled={disabled || !valid} onClick={() => setOpen(true)}>
          {submitting ? <Spinner /> : <Server />}Prepare server
        </Button>
      </div>
      <p id={id + '-hint'} className={draft && !valid ? 'text-[13px] text-destructive' : hint}>
        Use 1–63 lowercase letters, digits or hyphens. Start and end with a letter or digit.
      </p>
    </>}
    {server?.state !== 'retired' && !servers.holds?.[item.id] && <>
      <Button size="sm" disabled={disabled || !valid} onClick={() => setConfirmation('')}>
        {current && provision.isPending && <Spinner />}Create or resume private cluster
      </Button>
      <AlertDialog open={confirmation !== undefined} onOpenChange={visible => !visible && setConfirmation(undefined)}>
        <AlertDialogContent className="max-h-[90dvh] overflow-y-auto [overflow-wrap:anywhere]">
          <AlertDialogHeader>
            <AlertDialogTitle>Create private cluster {slug}?</AlertDialogTitle>
            <AlertDialogDescription>
              Manager will prepare credentials and workspaces, then start the database, proxies, apps and private gateways
              on {item.plan.members.map(m => m.nodeId).join(', ')} for {host}. Existing steps will be checked.
              This can write persistent data and open private ports. Public traffic stays unchanged.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <Label htmlFor={id + '-confirm'}>Type CREATE {slug}</Label>
          <Input id={id + '-confirm'} value={confirmation ?? ''} autoComplete="off" spellCheck={false}
            onChange={event => setConfirmation(event.target.value)} />
          <AlertDialogFooter>
            <AlertDialogCancel>Cancel</AlertDialogCancel>
            <AlertDialogAction disabled={disabled || !valid || confirmation !== 'CREATE ' + slug}
              onClick={() => {
                if (confirmation === 'CREATE ' + slug) provision.mutate({ id: item.id, slug, confirm: confirmation })
              }}>Confirm private creation</AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
      {current && provision.isPending && <p role="status">Creating private cluster. Refreshing seat progress…</p>}
      {current && provision.isError && <p role="alert">Creation could not be confirmed. {provision.error.message} Review the latest seat records before resuming.</p>}
      {current && provision.isSuccess && server?.slug === provision.data.slug &&
        <p role="status">Private startup confirmed for {slug}. Verify live health before routing traffic.</p>}
    </>}
    {server?.state !== 'retired' && <AlertDialog open={open} onOpenChange={setOpen}>
      <AlertDialogContent className="max-h-[90dvh] overflow-y-auto [overflow-wrap:anywhere]">
        <AlertDialogHeader>
          <AlertDialogTitle>{server ? 'Retire this server identity?' : 'Prepare this server identity?'}</AlertDialogTitle>
          <AlertDialogDescription>
            {server ? <>Retiring <strong>{slug}</strong> permanently invalidates its startup manifest and project keys.
              Manager removes the encrypted keys from its active records. Existing backups may retain encrypted copies.
              <span className="mt-2 block">This allocation cannot prepare another server.
                The slug, HTTP host <strong>{host}</strong>, ports and capacity remain reserved until you release the allocation.</span></>
              : <>Manager will check all three Agents and reserve <strong>{slug}</strong> and <strong>{host}</strong> until you release this allocation.
                The slug cannot be changed.
                <span className="mt-2 block">Manager encrypts new project keys with its master key and saves them locally in the same transaction as the startup manifest.
                  No keys are displayed, downloaded or sent to Agents.</span>
                <span className="mt-2 block">No services start and no data is migrated.</span></>}
          </AlertDialogDescription>
        </AlertDialogHeader>
        <AlertDialogFooter>
          <AlertDialogCancel>Cancel</AlertDialogCancel>
          <AlertDialogAction variant={server ? 'destructive' : 'default'} disabled={disabled || !valid || (!!server && retirementBlocked)} onClick={confirm}>
            {server ? 'Confirm retirement' : 'Confirm preparation'}
          </AlertDialogAction>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>}
  </section>
}
