import { useEffect, useId, useRef, useState, type FormEvent } from 'react'
import { apiFetch } from '@/api/client'
import { Button } from '@/components/ui/button'
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'

type Props = { serverId: string }
type Receipt = { token: string; expiresAt: string }

export function FunctionToken({ serverId }: Props) {
  return <TokenDialog key={serverId} serverId={serverId} />
}

function TokenDialog({ serverId }: Props) {
  const [open, setOpen] = useState(false)
  return <>
    <Button type="button" variant="outline" size="sm" aria-haspopup="dialog" onClick={() => setOpen(true)}>
      Get temporary JWT
    </Button>
    {open && <Dialog open onOpenChange={setOpen}>
      <DialogContent>
        <DialogHeader>
          <DialogTitle>Temporary project JWT</DialogTitle>
          <DialogDescription>
            This token grants project-wide anon permissions for five minutes, including access outside Edge Functions.
            Closing this dialog clears the display. Any copies remain valid until expiry.
          </DialogDescription>
        </DialogHeader>
        <TokenRequest serverId={serverId} />
      </DialogContent>
    </Dialog>}
  </>
}

function TokenRequest({ serverId }: Props) {
  const id = useId()
  const request = useRef<AbortController | null>(null)
  const [pending, setPending] = useState(false)
  const [notice, setNotice] = useState('')
  const [receipt, setReceipt] = useState<Receipt>()
  useEffect(() => () => request.current?.abort(), [])
  useEffect(() => {
    if (!receipt) return
    const expire = () => {
      setReceipt(undefined)
      setNotice('The token expired. Confirm your password to issue a new one.')
    }
    const remaining = Date.parse(receipt.expiresAt) - Date.now()
    const timer = window.setTimeout(expire, Math.min(remaining, 300_000))
    return () => window.clearTimeout(timer)
  }, [receipt])

  async function issue(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    event.stopPropagation()
    if (request.current || receipt) return
    const password = new FormData(event.currentTarget).get('password')
    event.currentTarget.reset()
    if (typeof password !== 'string' || password.length === 0) return
    const controller = new AbortController()
    request.current = controller
    setPending(true)
    setNotice('')
    try {
      const data = await apiFetch<Receipt>('/api/ha/servers/' + encodeURIComponent(serverId) + '/functions/token', {
        method: 'POST', cache: 'no-store', signal: controller.signal, body: JSON.stringify({ password }),
      })
      if (controller.signal.aborted) return
      if (typeof data.token !== 'string' || !/^[\w-]+\.[\w-]+\.[\w-]+$/.test(data.token) ||
        typeof data.expiresAt !== 'string' || !(Date.parse(data.expiresAt) > Date.now())) {
        throw new Error('Invalid token receipt')
      }
      setReceipt({ token: data.token, expiresAt: data.expiresAt })
    } catch {
      if (!controller.signal.aborted) setNotice('Could not issue the token. Check your administrator password and server status.')
    } finally {
      request.current = null
      if (!controller.signal.aborted) setPending(false)
    }
  }

  if (receipt) return <div className="min-w-0 space-y-2">
    <Label htmlFor={id}>Bearer token</Label>
    <textarea id={id} className="w-full break-all rounded-md border p-2 font-mono text-xs" readOnly rows={5}
      spellCheck={false} value={receipt.token} onFocus={event => event.currentTarget.select()} />
    <p>Expires at <time dateTime={receipt.expiresAt}>{new Date(receipt.expiresAt).toLocaleTimeString()}</time>.</p>
    <p className="text-muted-foreground">Send as <code>Authorization: Bearer &lt;token&gt;</code>.</p>
  </div>

  return <form className="space-y-3" autoComplete="off" onSubmit={event => void issue(event)}>
    <Label htmlFor={id}>Administrator password</Label>
    <Input id={id} name="password" type="password" required disabled={pending} autoComplete="off" />
    {notice && <p role="alert">{notice}</p>}
    <Button type="submit" disabled={pending}>{pending ? 'Issuing…' : 'Confirm and issue token'}</Button>
  </form>
}
