import { useEffect, useState } from 'react'
import { useRouteError } from 'react-router-dom'

// Let the router commit the target URL before recovering. A reload in the
// preload event itself would reopen the previous tab and can race navigation.
const preloadErrors = new WeakSet<object>()
window.addEventListener('vite:preloadError', event => {
  const { payload } = event as Event & { payload?: unknown }
  if (payload && typeof payload === 'object') preloadErrors.add(payload)
})

async function hasNewEntry() {
  const current = document.querySelector<HTMLScriptElement>('script[type="module"][src^="/assets/index-"]')
  if (!current) return false
  const response = await fetch('/index.html', { cache: 'no-store', redirect: 'error' })
  if (!response.ok || !response.headers.get('content-type')?.startsWith('text/html')) return false
  const next = (await response.text()).match(/<script\b[^>]*\bsrc="(\/assets\/index-[\w-]{8}\.js)"/)?.[1]
  return !!next && current.getAttribute('src') !== next
}

export async function recoverPage(error: unknown, active: () => boolean, reload: () => void) {
  if (!preloadErrors.has(error as object)) return false
  const target = window.location.href
  try {
    if (!await hasNewEntry() || !active() || target !== window.location.href) return false
    // Store only a timestamp, never a project URL or authentication data.
    const key = 'manager:asset-reload'
    const now = Date.now()
    if (now - Number(sessionStorage.getItem(key)) <= 60_000) return false
    sessionStorage.setItem(key, String(now))
    reload()
    return true
  } catch {
    // Offline, failed response or unavailable tab storage: no automatic retry.
    return false
  }
}

export function RouteLoadError() {
  const error = useRouteError()
  const [failed, setFailed] = useState(false)
  useEffect(() => {
    let active = true
    void recoverPage(error, () => active, () => window.location.reload()).then(reloading => {
      if (active && !reloading) setFailed(true)
    })
    return () => { active = false }
  }, [error])
  if (!failed) return <div className="splash">Loading workspace…</div>
  return <main className="page" role="alert">
    <p>Unable to load this page.</p>
    <button type="button" className="underline" onClick={() => window.location.reload()}>Reload page</button>
  </main>
}
