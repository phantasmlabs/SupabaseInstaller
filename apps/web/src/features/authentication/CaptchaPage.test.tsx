import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { RouterProvider } from 'react-router-dom'
import { createAppRouter } from '../../app/router'
import { defaultConfiguration } from '../projects/projectSchema'

function openCaptcha(configured = false) {
  vi.stubGlobal('PointerEvent', class extends window.MouseEvent {})
  const config = defaultConfiguration()
  const captcha = configured ? { provider: 'turnstile', enabled: true, siteKey: 'public-key', secretSet: true, secret: { action: '' } } : undefined
  const fetchMock = vi.fn(async (input: string | URL, init?: RequestInit) => {
    const path = String(input)
    if (path.endsWith('/session')) return Response.json({ username: 'admin', mustChangePassword: false, csrfToken: 'csrf' })
    if (path.endsWith('/configuration')) return Response.json({ projectId: 'bee', revision: 7, lastGoodRevision: 7, configuration: { ...config, auth: { ...config.auth, captcha } } })
    if (path.endsWith('/configuration/captcha/test') && init?.method === 'POST') return Response.json({ success: true })
    if (path.endsWith('/configuration/captcha') && init?.method === 'PATCH') return Response.json({ projectId: 'bee', operationId: 'op', revision: 8 })
    throw new Error(path)
  })
  vi.stubGlobal('fetch', fetchMock)
  window.history.pushState({}, '', '/projects/bee/authentication/captcha')
  const router = createAppRouter()
  render(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}><RouterProvider router={router} /></QueryClientProvider>)
  return { fetchMock, router, user: userEvent.setup() }
}

it('starts disabled, validates keys and only saves CAPTCHA after confirmation', async () => {
  const { fetchMock, router, user } = openCaptcha()
  const toggle = await screen.findByRole('switch', { name: /Enable CAPTCHA/ }, { timeout: 5000 })
  expect(toggle).not.toBeChecked()
  await user.click(toggle)
  await user.click(screen.getByRole('button', { name: 'Save changes' }))
  expect(screen.getByText('Enter a valid public site key.')).toBeVisible()
  await user.selectOptions(screen.getByRole('combobox'), 'hcaptcha')
  await user.type(screen.getByLabelText('Site key'), 'public')
  await user.type(screen.getByLabelText('Secret key'), 'private')
  await user.click(screen.getByRole('button', { name: 'Save changes' }))
  expect(fetchMock.mock.calls.some(([, init]) => init?.method === 'PATCH')).toBe(false)
  await user.click(screen.getByRole('button', { name: 'Confirm and apply' }))
  const patch = () => fetchMock.mock.calls.find(([, init]) => init?.method === 'PATCH')
  await waitFor(() => expect(patch()?.[0]).toBe('/api/projects/bee/configuration/captcha'))
  expect(JSON.parse(patch()?.[1]?.body as string)).toEqual({ value: { enabled: true, provider: 'hcaptcha', siteKey: 'public', secretSet: false, secret: { action: 'replace', value: 'private' } } })
  router.dispose()
})

it('tests saved keys without reading the secret or using a token twice', async () => {
  const { fetchMock, router, user } = openCaptcha(true)
  const token = await screen.findByLabelText('Response token')
  expect(screen.getByLabelText('Secret key')).toHaveValue('')
  await user.type(token, 'one-use')
  await user.click(screen.getByRole('button', { name: 'Test CAPTCHA' }))
  expect(await screen.findByText('Provider accepted the token.')).toBeVisible()
  expect(token).toHaveValue('')
  const test = fetchMock.mock.calls.find(([, init]) => init?.method === 'POST')
  expect(test?.[0]).toBe('/api/projects/bee/configuration/captcha/test')
  expect(JSON.parse(test?.[1]?.body as string)).toEqual({ revision: 7, token: 'one-use' })
  await user.selectOptions(screen.getByRole('combobox'), 'hcaptcha')
  await user.type(screen.getByLabelText('Site key'), 'new-public')
  await user.click(screen.getByRole('button', { name: 'Save changes' }))
  expect(screen.getByText(/Enter the secret key for this provider/)).toBeVisible()
  router.dispose()
})
