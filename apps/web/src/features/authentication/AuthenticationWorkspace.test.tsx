import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { RouterProvider } from 'react-router-dom'
import { createAppRouter } from '../../app/router'
import { defaultConfiguration } from '../projects/projectSchema'

const configurationResponse = () => ({ projectId: 'bee', revision: 1, lastGoodRevision: 1, configuration: defaultConfiguration() })
function stubWorkspaceFetch() {
  vi.stubGlobal('fetch', vi.fn(async (input: string | URL) => {
    const path = String(input)
    const body = path.endsWith('/api/session')
      ? { username: 'admin', mustChangePassword: false, csrfToken: 'csrf-token' }
      : path.endsWith('/api/projects/bee/configuration')
        ? configurationResponse()
        : undefined
    if (!body) throw new Error(`Unexpected request: ${path}`)
    return new Response(JSON.stringify(body), { status: 200, headers: { 'Content-Type': 'application/json' } })
  }))
}

it('renders sign-in providers in the authentication workspace without configuration tabs', async () => {
  stubWorkspaceFetch()
  window.history.pushState({}, '', '/projects/bee/authentication/sign-in-providers')
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  const router = createAppRouter()
  await waitFor(() => expect(router.state.initialized).toBe(true), { timeout: 3000 })

  render(<QueryClientProvider client={queryClient}><RouterProvider router={router} /></QueryClientProvider>)

  expect(await screen.findByRole('heading', { name: 'Sign In / Providers' })).toBeVisible()
  expect(screen.getByRole('navigation', { name: 'Authentication navigation' })).toBeVisible()
  expect(screen.queryByRole('tablist', { name: /configuration/i })).not.toBeInTheDocument()
  router.dispose()
})

it('keeps only the requested Authentication configuration links', async () => {
  stubWorkspaceFetch()
  window.history.pushState({}, '', '/projects/bee/authentication/emails')
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  const router = createAppRouter()
  await waitFor(() => expect(router.state.initialized).toBe(true), { timeout: 3000 })

  render(<QueryClientProvider client={queryClient}><RouterProvider router={router} /></QueryClientProvider>)

  expect(await screen.findByRole('link', { name: 'Project Overview' })).toBeVisible()
  expect(await screen.findByRole('link', { name: 'Emails' })).toHaveAttribute('aria-current', 'page')
  expect(screen.getByRole('heading', { name: 'Authentication', level: 1 })).toBeVisible()
  expect(screen.getByText('NOTIFICATIONS')).toBeVisible()
  const links = screen.getByRole('navigation', {name:'Authentication navigation'}).querySelectorAll('a')
  expect(Array.from(links, link => link.textContent)).toEqual([
    'Emails', 'Sign In / Providers', 'Rate Limits', 'Multi-Factor', 'URL Configuration', 'CAPTCHA',
  ])
  expect(screen.getByRole('link', { name: 'Sign In / Providers' })).toBeVisible()
  expect(screen.getByRole('link', { name: 'Rate Limits' })).toBeVisible()
  expect(screen.getByRole('link', { name: 'Multi-Factor' })).toBeVisible()
  expect(screen.getByRole('link', { name: 'URL Configuration' })).toBeVisible()
  expect(screen.queryByRole('link', { name: 'Users' })).not.toBeInTheDocument()
  expect(screen.queryByRole('link', { name: 'OAuth Apps' })).not.toBeInTheDocument()
  expect(screen.queryByRole('link', { name: /Passkeys/i })).not.toBeInTheDocument()
  router.dispose()
})

it('renders URL Configuration with the official site and redirect URL copy', async () => {
  stubWorkspaceFetch()
  window.history.pushState({}, '', '/projects/bee/authentication/url-configuration')
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  const router = createAppRouter()
  await waitFor(() => expect(router.state.initialized).toBe(true), { timeout: 3000 })

  render(<QueryClientProvider client={queryClient}><RouterProvider router={router} /></QueryClientProvider>)

  expect(await screen.findByRole('heading', { name: 'URL Configuration' })).toBeVisible()
  expect(screen.getByText(/doesn't match one from the allow list/)).toBeVisible()
  expect(screen.getByText(/Wildcards cannot be used here/)).toBeVisible()
  expect(screen.getByText(/URLs that auth providers are permitted to redirect to post authentication/)).toBeVisible()
  expect(screen.getByRole('button', { name: 'Add URL' })).toBeVisible()
  router.dispose()
})

it.each([320, 700, 768])('opens the named Authentication drawer at %s px and closes it on selection', async (width) => {
  Object.defineProperty(window, 'innerWidth', { configurable: true, value: width })
  vi.stubGlobal('matchMedia', vi.fn(() => ({ matches: true, addEventListener: vi.fn(), removeEventListener: vi.fn() })))
  stubWorkspaceFetch()
  window.history.pushState({}, '', '/projects/bee/authentication/emails')
  const queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  const router = createAppRouter()
  await waitFor(() => expect(router.state.initialized).toBe(true), { timeout: 3000 })
  const user = userEvent.setup()

  render(<QueryClientProvider client={queryClient}><RouterProvider router={router} /></QueryClientProvider>)

  const trigger = await screen.findByRole('button', { name: 'Open authentication navigation' })
  expect(trigger).toHaveAttribute('aria-haspopup', 'dialog')
  expect(trigger).toHaveAttribute('aria-expanded', 'false')
  await user.click(trigger)
  expect(trigger).toHaveAttribute('aria-expanded', 'true')
  expect(await screen.findByRole('navigation', { name: 'Authentication navigation' })).toBeVisible()
  expect(screen.getByRole('dialog', { name: 'Authentication navigation' })).toHaveAttribute('id', trigger.getAttribute('aria-controls'))
  await user.click(screen.getByRole('link', { name: 'Rate Limits' }))
  expect(await screen.findByRole('heading', { name: 'Rate Limits' })).toBeVisible()
  expect(trigger).toHaveAttribute('aria-expanded', 'false')
  router.dispose()
})

it.each([
  ['emails', 'Emails'],
  ['rate-limits', 'Rate Limits'],
  ['captcha', 'CAPTCHA'],
  ['multi-factor', 'Multi-Factor Authentication (MFA)'],
] as const)('shares section spacing and a single current navigation item on %s', async (path, heading) => {
  Object.defineProperty(window, 'innerWidth', { configurable: true, value: 1024 })
  vi.stubGlobal('matchMedia', vi.fn(() => ({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() })))
  stubWorkspaceFetch()
  window.history.pushState({}, '', `/projects/bee/authentication/${path}`)
  const router = createAppRouter()
  await waitFor(() => expect(router.state.initialized).toBe(true), { timeout: 3000 })
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  try {
    render(<QueryClientProvider client={client}><RouterProvider router={router} /></QueryClientProvider>)
    const title = await screen.findByRole('heading', { name: heading, level: 1 })
    const page = title.closest('main')
    if (path === 'emails') expect(page?.querySelectorAll('.dashboard-section').length).toBeGreaterThan(0)
    else expect(page).toHaveClass('dashboard-stack')
    const navigation = screen.getByRole('navigation', { name: 'Authentication navigation' })
    const current = navigation.querySelectorAll('[aria-current="page"]')
    expect(current).toHaveLength(1)
    expect(current[0]).toHaveAttribute('href', `/projects/bee/authentication/${path}`)
  } finally {
    router.dispose()
  }
})
