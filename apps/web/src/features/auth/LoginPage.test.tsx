import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { act, render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter } from 'react-router-dom'
import { LoginPage } from './LoginPage'

function client(siteKey?: string) {
  const queryClient = new QueryClient()
  queryClient.setQueryData(['setup-status'], { required: false, turnstileSiteKey: siteKey })
  return queryClient
}

afterEach(() => {
  vi.unstubAllGlobals()
  delete window.turnstile
})

it('associates login fields with descriptions', () => {
  render(<QueryClientProvider client={client()}><MemoryRouter><LoginPage /></MemoryRouter></QueryClientProvider>)
  expect(screen.getByLabelText('Username')).toHaveAttribute('aria-describedby')
  expect(screen.getByLabelText('Password')).toHaveAttribute('aria-describedby')
})

it('announces a login error on the associated form', async () => {
  const user = userEvent.setup()
  vi.stubGlobal('fetch', vi.fn().mockResolvedValue(new Response(JSON.stringify({ error: { message: 'Invalid credentials' } }), { status: 401 })))
  render(<QueryClientProvider client={client()}><MemoryRouter><LoginPage /></MemoryRouter></QueryClientProvider>)
  await user.type(screen.getByLabelText('Username'), 'admin')
  await user.type(screen.getByLabelText('Password'), 'wrong-password')
  await user.click(screen.getByRole('button', { name: 'Sign in' }))
  expect(await screen.findByRole('alert')).toHaveTextContent('Invalid credentials')
})

it.each(['Username', 'Password', 'Authenticator or recovery code'])('submits current autofilled values once on Enter in %s', async label => {
  const user = userEvent.setup()
  const send = vi.fn().mockResolvedValue(new Response('{}', { status: 401 }))
  vi.stubGlobal('fetch', send)
  render(<QueryClientProvider client={client()}><MemoryRouter><LoginPage /></MemoryRouter></QueryClientProvider>)
  // Password managers can populate native fields without dispatching change.
  ;(screen.getByLabelText('Username') as HTMLInputElement).value = 'admin'
  ;(screen.getByLabelText('Password') as HTMLInputElement).value = 'example'
  screen.getByLabelText(label).focus()
  await user.keyboard('{Enter}')
  await screen.findByRole('alert')
  expect(send).toHaveBeenCalledTimes(1)
  expect(JSON.parse(send.mock.calls[0][1].body)).toMatchObject({ username: 'admin', password: 'example' })
})

it('requires a fresh verification for each login and submits the token with Enter', async () => {
  const user = userEvent.setup()
  const send = vi.fn().mockResolvedValue(new Response('{}', { status: 403 }))
  vi.stubGlobal('fetch', send)
  let verify!: (token: string) => void
  let expire!: () => void
  window.turnstile = {
    render: (_, options) => {
      expect(options.action).toBe('login')
      verify = options.callback
      expire = options['expired-callback']
      return 'widget'
    },
    remove: vi.fn(),
  }
  render(<QueryClientProvider client={client('site')}><MemoryRouter><LoginPage /></MemoryRouter></QueryClientProvider>)
  await user.type(screen.getByLabelText('Username'), 'admin')
  await user.type(screen.getByLabelText('Password'), 'example{Enter}')
  expect(send).not.toHaveBeenCalled()
  act(() => verify('first'))
  act(() => expire())
  await user.keyboard('{Enter}')
  expect(send).not.toHaveBeenCalled()
  act(() => verify('second'))
  await user.keyboard('{Enter}')
  await screen.findByRole('alert')
  expect(send).toHaveBeenCalledTimes(1)
  expect(JSON.parse(send.mock.calls[0][1].body).turnstileToken).toBe('second')
  expect(screen.getByRole('button', { name: 'Sign in' })).toBeDisabled()
  expect(window.turnstile.remove).toHaveBeenCalledWith('widget')
})
