import { useState } from 'react'
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from '@/components/ui/card'
import { Input } from '@/components/ui/input'
import { Textarea } from '@/components/ui/textarea'
import { Toggle } from '../project/configuration/fields'
import type { SocialCredentialInput } from '../../api/types'

export const channels = [
  { id: 'wechat', name: 'WeChat', help: 'Use a website app from the WeChat Open Platform for QR login.' },
  { id: 'weibo', name: 'Weibo', help: 'Register a website application with Weibo and set the exact authorization callback URL.' },
  { id: 'alipay', name: 'Alipay', help: 'Requires web authorization with open_id. Use a 2048-bit RSA2 application private key.' },
  { id: 'taobao', name: 'Taobao', help: 'Confirm that your app can authorize the intended users and return taobao_user_id. Seller authorization alone does not provide consumer login.' },
  { id: 'douyin', name: 'Douyin', help: 'Use a Douyin website application with QR login and user_info access.' },
  { id: 'tiktok', name: 'TikTok', help: 'Register this callback in Login Kit for Web and request user.info.basic.' },
] as const
export type Channel = typeof channels[number]
export type SocialDraft = Partial<Record<Channel['id'], SocialCredentialInput>>
type Saved = { registered: boolean; publicKeySet: boolean; secretSet: boolean; certificatesSet: boolean }

function CertificateField({ label, value, retained, change }: {
  label: string; value?: string; retained?: boolean; change: (value: string) => void
}) {
  const [error, setError] = useState('')
  return <div className="grid gap-2 text-sm">
    <label className="grid gap-2">{label}
      <Textarea aria-label={label} autoComplete="off" spellCheck={false} required={!retained} value={value ?? ''}
        placeholder={retained ? 'Leave blank to keep the saved certificate' : 'Paste PEM or choose a file below'}
        onChange={event => { setError(''); change(event.target.value) }} />
    </label>
    <Input type="file" aria-label={`Load ${label}`} accept=".crt,.pem,.cer" onChange={async event => {
      const file = event.target.files?.[0]
      event.target.value = ''
      if (!file) return
      try {
        if (file.size > 32768) throw new Error()
        const text = await file.text()
        if (!text.trim().startsWith('-----BEGIN CERTIFICATE-----')) throw new Error()
        change(text.trim())
        setError('')
      } catch { setError('Choose a PEM certificate file up to 32 KB. No changes were made.') }
    }} />
    {error && <p role="alert" className="text-destructive">{error}</p>}
  </div>
}

export function CredentialFields({ channel, saved, value, update }: {
  channel: Channel; saved?: Saved; value: SocialCredentialInput; update: (patch: Partial<SocialCredentialInput>) => void
}) {
  const idLabel = channel.id === 'douyin' || channel.id === 'tiktok' ? 'Client Key' : channel.id === 'weibo' || channel.id === 'taobao' ? 'App Key' : 'AppID'
  const cert = value.mode === 'certificate'
  return <>
    <label className="grid gap-2 text-sm">{idLabel}
      <Input aria-label={idLabel} required value={value.appId} readOnly={!!saved?.registered} placeholder={channel.id === 'wechat' ? 'wx…' : idLabel} onChange={e => update({ appId: e.target.value.trim() })} />
      <span className="text-xs text-muted-foreground">The {idLabel} identifies your users and cannot be changed after first enabling login.</span>
    </label>
    {channel.id === 'alipay' ? <>
      <Toggle label="Certificate mode" checked={cert} onChange={on => update({
        mode: on ? 'certificate' : 'publicKey', publicKey: '', appCert: '', platformCert: '', rootCert: '',
      })} description={cert ? 'Use the matching application certificate, Alipay public certificate and Alipay root bundle.' : 'Verify responses with the Alipay public key.'} />
      <label className="grid gap-2 text-sm">Application private key
        <Textarea autoComplete="off" spellCheck={false} required={!saved?.secretSet} value={value.appSecret} onChange={e => update({ appSecret: e.target.value })}
          placeholder={saved?.secretSet ? 'Leave blank to keep the current private key' : 'PKCS#8 or PKCS#1, PEM or Base64'} />
      </label>
      {cert ? <>
        <CertificateField label="Application certificate" retained={saved?.certificatesSet} value={value.appCert} change={appCert => update({ appCert })} />
        <CertificateField label="Alipay public certificate" retained={saved?.certificatesSet} value={value.platformCert} change={platformCert => update({ platformCert })} />
        <CertificateField label="Alipay root certificate bundle" retained={saved?.certificatesSet} value={value.rootCert} change={rootCert => update({ rootCert })} />
      </> : <label className="grid gap-2 text-sm">Alipay public key
        <Textarea autoComplete="off" spellCheck={false} required={!saved?.publicKeySet} value={value.publicKey ?? ''} onChange={e => update({ publicKey: e.target.value })}
          placeholder={saved?.publicKeySet ? 'Leave blank to keep the current public key' : 'Alipay verification key, PEM or Base64'} />
      </label>}
    </> : <label className="grid gap-2 text-sm">AppSecret
      <Input type="password" autoComplete="new-password" required={!saved?.secretSet} value={value.appSecret}
        placeholder={saved?.secretSet ? 'Leave blank to keep the current secret' : 'Enter AppSecret'} onChange={e => update({ appSecret: e.target.value.trim() })} />
    </label>}
  </>
}

export function missingCredentials(draft: SocialDraft) {
  return channels.find(({ id }) => {
    const value = draft[id]
    if (!value) return false
    if (!value.appId.trim() || !value.appSecret.trim()) return true
    if (id !== 'alipay') return false
    return value.mode === 'certificate' ? !value.appCert?.trim() || !value.platformCert?.trim() || !value.rootCert?.trim() : !value.publicKey?.trim()
  })
}

export function SocialSetup({ draft, setDraft }: { draft: SocialDraft; setDraft: React.Dispatch<React.SetStateAction<SocialDraft>> }) {
  return <Card className="mt-6">
    <CardHeader>
      <CardTitle><h2>Social login</h2></CardTitle>
      <CardDescription>Optional. Save encrypted credentials now. After installation, register each callback URL and enable login in Third-Party Auth.</CardDescription>
    </CardHeader>
    <CardContent className="divide-y">
      {channels.map(channel => {
        const id = channel.id
        const value = draft[id]
        return <fieldset key={id} className="grid min-w-0 gap-4 py-4 first:pt-0 last:pb-0">
          <Toggle className="text-sm" label={`Configure ${channel.name}`} checked={!!value} onChange={on => setDraft(previous => {
            const next = { ...previous }
            if (on) next[id] = { appId: '', appSecret: '' }
            else delete next[id]
            return next
          })} />
          {value && <>
            <p className="text-xs text-muted-foreground">{channel.help}</p>
            <CredentialFields channel={channel} value={value} update={patch => setDraft(prev => {
              const current = prev[id]
              return current ? { ...prev, [id]: { ...current, ...patch } } : prev
            })} />
          </>}
        </fieldset>
      })}
    </CardContent>
  </Card>
}
