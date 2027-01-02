import { recoverPage } from './RouteLoadError'

const entry = document.createElement('script')
entry.type = 'module'
entry.src = '/assets/index-abcdefgh.js'
const reload = vi.fn()
const active = () => true
function preloadFailure() {
  const payload = new TypeError('dynamic import failed')
  window.dispatchEvent(Object.assign(new Event('vite:preloadError'), { payload }))
  return payload
}
function html(hash = '1234-ab_') {
  return new Response(`<script type="module" crossorigin src="/assets/index-${hash}.js"></script>`,
    { headers: { 'Content-Type': 'text/html; charset=utf-8' } })
}

beforeEach(() => {
  document.head.appendChild(entry)
  reload.mockClear()
  vi.stubGlobal('fetch', vi.fn(async () => html()))
})
afterEach(() => {
  entry.remove()
  sessionStorage.removeItem('manager:asset-reload')
  vi.restoreAllMocks()
})

it('recovers once across simultaneous missing chunks after an upgrade', async () => {
  await Promise.all(Array.from({ length: 9 }, () => recoverPage(preloadFailure(), active, reload)))
  expect(reload).toHaveBeenCalledTimes(1)
  expect(fetch).toHaveBeenCalledWith('/index.html', { cache: 'no-store', redirect: 'error' })
  expect(sessionStorage.getItem('manager:asset-reload')).toMatch(/^\d+$/)
})

it('ignores unrelated API and render errors even with identical text', async () => {
  const failure = preloadFailure()
  for (const other of [new TypeError(failure.message), new Response('', {status: 403}), undefined]) {
    expect(await recoverPage(other, active, reload)).toBe(false)
  }
  expect(fetch).not.toHaveBeenCalled()
  expect(reload).not.toHaveBeenCalled()
})

it('never reloads a superseded navigation', async () => {
  await recoverPage(preloadFailure(), () => false, reload)
  expect(reload).not.toHaveBeenCalled()
})

it('does not loop on unchanged assets, broken responses or unavailable storage', async () => {
  vi.mocked(fetch).mockResolvedValueOnce(html('abcdefgh')).mockResolvedValueOnce(html('invalid'))
    .mockResolvedValueOnce(new Response('', {status: 503})).mockRejectedValueOnce(new Error('offline'))
  for (let i = 0; i < 4; i++) await recoverPage(preloadFailure(), active, reload)
  expect(reload).not.toHaveBeenCalled()
  vi.stubGlobal('sessionStorage', { getItem: () => null, setItem: () => { throw new Error('denied') }, removeItem: vi.fn() })
  await recoverPage(preloadFailure(), active, reload)
  expect(reload).not.toHaveBeenCalled()
})
