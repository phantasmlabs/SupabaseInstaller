import { LoginReport, SocialActivity, type Activity } from './SocialActivity'
import { SocialIntegration } from './SocialIntegration'
import { useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { ExternalLink } from 'lucide-react'
import { toast } from 'sonner'
import { Button } from '@/components/ui/button'
import { channels, CredentialFields, type Channel } from './SocialCredentials'
import { Sheet, SheetContent, SheetHeader, SheetTitle } from '@/components/ui/sheet'
import { ProviderRow } from './ProviderRow'
import type { SocialCredentialInput } from '../../api/types'
import { apiFetch } from '../../api/client'
import { ReadOnlyField, Toggle } from '../project/configuration/fields'

type Settings = {
  activity?: Activity[] | null
  mode?: SocialCredentialInput['mode']
  certificatesSet: boolean
  gateway: 'disabled' | 'ready' | 'degraded' | 'unavailable'
  appId: string
  registered: boolean
  secretSet: boolean
  publicKeySet: boolean
  enabled: boolean
  callback: string
  projectUrl?: string
  loginUrl: string
  revision: string
  needsSync: boolean
}

export function SocialProviders({ projectId, initial, ha = false, k3s = false }: { k3s?: boolean; ha?: boolean; projectId: string; initial?: string | null }) {
  const [selected, select] = useState(() => channels.find(channel => channel.id === initial)?.id)
  return <section className="dashboard-section">
    <div><h2>Auth Providers</h2><p className="muted mt-1">Authenticate your users through third-party login providers.</p></div>
    <div className="auth-settings-card auth-provider-list">
      {channels.map(channel => <Provider key={channel.id} channel={channel} projectId={projectId} ha={ha} k3s={k3s}
        open={selected === channel.id} onOpenChange={open => select(open ? channel.id : undefined)} />)}
    </div>
  </section>
}

function Provider({ projectId, channel, ha, k3s, open, onOpenChange }: { k3s: boolean; ha: boolean; projectId: string; channel: Channel; open: boolean; onOpenChange: (open: boolean) => void }) {
  const path = k3s
    ? `/api/elastic/auth/social/${channel.id}?project=${encodeURIComponent(projectId)}`
    : `/api/${ha ? 'ha/servers' : 'projects'}/${encodeURIComponent(projectId)}/auth/social/${channel.id}`
  const query = useQuery({
    queryKey: [path],
    queryFn: () => apiFetch<Settings>(path),
    refetchOnWindowFocus: false,
    refetchInterval: open ? 30000 : false,
    retry: false,
  })
  return <>
    <ProviderRow item={channel.id} label={channel.name} enabled={query.data?.enabled} error={query.isError && !query.data} onClick={() => onOpenChange(true)} />
    <Sheet open={open} onOpenChange={onOpenChange}>
      <SheetContent aria-describedby={undefined} data-provider-drawer="true" className="authentication-provider-sheet w-full overflow-y-auto sm:max-w-[760px]">
        <SheetHeader><SheetTitle>{channel.name}</SheetTitle><p className="muted mt-1">{channel.help}</p></SheetHeader>
        <div className="grid gap-5 px-5 pb-5">
    {query.isPending ? <p role="status">Loading settings…</p> :
      query.isError && !query.data ? <div role="alert">{query.error.message} <Button variant="outline" onClick={() => query.refetch()}>Retry</Button></div> :
      <>
        <div className="flex items-center justify-between gap-4 rounded-lg border border-border px-4 py-3">
          <div role="status" className="text-sm">
            <span className="font-medium">{query.data.gateway === 'degraded' ? 'One gateway replica offline' : query.data.gateway === 'ready' ? (ha ? 'Both gateway replicas connected' : 'Gateway connected') : query.data.gateway === 'unavailable' ? 'Gateway unavailable' : 'Gateway not configured'}</span>
            <p className="mt-1 text-xs text-muted-foreground">{query.data.gateway === 'ready'
              ? 'Register the callback URL below with your provider, then save and test sign-in.'
              : query.data.gateway === 'degraded' ? 'Login remains available. Check both gateway containers before maintenance.' : query.data.gateway === 'unavailable' ? 'Check the oauth-gateway container and its private connection to Manager.' : ha || k3s ? 'Check the cluster gateway configuration.' : 'Check the project HTTPS domain and update the standalone installation.'}</p>
          </div>
          <Button type="button" variant="outline" disabled={query.isFetching} onClick={() => query.refetch()}>{query.isFetching ? 'Checking…' : 'Check again'}</Button>
        </div>
        <SettingsForm channel={channel} key={path + query.data.revision} path={path} saved={query.data} />
        <SocialActivity events={query.data.activity} />
        {ha && <LoginReport local />}
      </>}
        </div>
      </SheetContent>
    </Sheet>
  </>
}

function SettingsForm({ path, saved, channel }: { path: string; saved: Settings; channel: Channel }) {
  const cache = useQueryClient()
  const [credentials, setCredentials] = useState<SocialCredentialInput>({ appId: saved.appId, appSecret: '', mode: saved.mode || undefined })
  const [enabled, setEnabled] = useState(saved.enabled)
  const save = useMutation({
    mutationFn: () => apiFetch<Settings>(path, {
      method: 'PUT',
      body: JSON.stringify({ ...credentials, appSecret: credentials.appSecret.trim(), enabled, revision: saved.revision }),
    }),
    onSuccess: data => {
      setCredentials({ appId: data.appId, appSecret: '', mode: data.mode || undefined })
      cache.setQueryData([path], data)
      toast.success(data.enabled ? channel.name + ' enabled. Test login to verify the connection.' : channel.name + ' settings saved.')
    },
  })
  return <form className="auth-settings-card" onSubmit={event => { event.preventDefault(); save.mutate() }}>
    <fieldset className="grid gap-5 p-5" disabled={save.isPending}>
      <Toggle label={`Enable ${channel.name}`} checked={enabled} onChange={setEnabled} disabled={(!saved.callback || saved.gateway === 'unavailable') && !enabled}
        description={saved.needsSync ? 'Gateway or project domain changed. Save again to sync.' : saved.enabled ? 'Last saved as enabled. Test login to check the connection.' : 'Currently disabled.'} />
      {saved.callback ? <ReadOnlyField label={`${channel.name} callback URL`} value={saved.callback} copy /> :
        <p className="text-sm text-muted-foreground">You can save credentials before the gateway is configured.</p>}
      <CredentialFields channel={channel} saved={saved} value={credentials} update={patch => setCredentials(current => ({ ...current, ...patch }))} />
      {save.isError && <p role="alert" className="text-sm text-destructive">{save.error.message}</p>}
      <div className="flex flex-wrap items-center justify-end gap-4">
        {saved.enabled && !saved.needsSync && (saved.gateway === 'ready' || saved.gateway === 'degraded') && saved.loginUrl && <a href={saved.loginUrl} target="_blank" rel="noopener noreferrer" className="inline-flex items-center gap-2 text-sm">Test saved login <ExternalLink size={14} /></a>}
        <Button type="submit" disabled={save.isPending || (enabled && (!saved.callback || saved.gateway === 'unavailable'))}>{save.isPending ? 'Saving…' : `Save ${channel.name} settings`}</Button>
      </div>
    </fieldset>
    <div className="min-w-0 px-5 pb-5"><SocialIntegration channel={channel} projectUrl={saved.projectUrl} /></div>
  </form>
}
