import { useEffect, useRef, useState } from 'react'
import { Button } from '@/components/ui/button'

type Turnstile = {
  render: (container: HTMLElement, options: {
    sitekey: string
    action: string
    size: 'flexible'
    callback: (token: string) => void
    'expired-callback': () => void
    'error-callback': () => boolean
  }) => string
  remove: (id: string) => void
}

declare global {
  interface Window { turnstile?: Turnstile }
}

export function LoginChallenge({ siteKey, onToken }: { siteKey: string; onToken: (value: string) => void }) {
  const container = useRef<HTMLDivElement>(null)
  const [failed, setFailed] = useState(false)
  const [attempt, setAttempt] = useState(0)
  useEffect(() => {
    let active = true
    let id: string | undefined
    let script: HTMLScriptElement | undefined
    const fail = () => {
      if (active) {
        onToken('')
        setFailed(true)
      }
      return true
    }
    const render = () => {
      if (!active || !container.current) return
      if (!window.turnstile) return fail()
      try {
        id = window.turnstile.render(container.current, {
          sitekey: siteKey, action: 'login', size: 'flexible',
          callback: token => { if (active) { setFailed(false); onToken(token) } },
          'expired-callback': () => { if (active) onToken('') },
          'error-callback': fail,
        })
      } catch { fail() }
    }
    if (window.turnstile) render()
    else {
      script = document.createElement('script')
      script.src = 'https://challenges.cloudflare.com/turnstile/v0/api.js?render=explicit'
      script.onload = render
      script.onerror = fail
      document.head.appendChild(script)
    }
    return () => {
      active = false
      if (id !== undefined) window.turnstile?.remove(id)
      script?.remove()
    }
  }, [siteKey, attempt, onToken])
  return <>
    <div ref={container} />
    {failed && <Button type="button" variant="outline" onClick={() => {
      setFailed(false)
      setAttempt(n => n + 1)
    }}>Retry verification</Button>}
  </>
}
