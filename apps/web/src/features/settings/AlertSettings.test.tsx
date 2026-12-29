import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { AlertSettings } from './AlertSettings'

it('submits the displayed revision and clears credentials after a conflict without retrying', async () => {
  const user = userEvent.setup()
  const policy = { revision: 4, latencyMs: 30, storageQueue: 0, storageJobs: 11, realtimeConnections: 100 }
  const fetcher = vi.fn(async (_: string, init: RequestInit) => init.method === 'POST'
    ? Response.json({ error: { code: 'CONFLICT', message: 'Reload settings.' } }, { status: 409 })
    : Response.json({ policy, configured: true, pending: 1, attempts: 1 }))
  vi.stubGlobal('fetch', fetcher)
  render(<QueryClientProvider client={new QueryClient()}><AlertSettings username="admin" /></QueryClientProvider>)
  const queue = await screen.findByLabelText('Storage queue')
  await user.clear(queue)
  await user.type(queue, '5')
  const pass = screen.getByLabelText('Your current password')
  const code = screen.getByLabelText('Fresh authenticator code')
  await user.type(pass, 'temporary password')
  await user.type(code, '123456')
  await user.click(screen.getByRole('button', { name: 'Save thresholds' }))
  await waitFor(() => expect(screen.getByRole('alert')).toHaveTextContent('Reload settings.'))
  expect(fetcher).toHaveBeenCalledTimes(2)
  expect(JSON.parse(String(fetcher.mock.calls[1][1].body))).toMatchObject({ action: 'save', policy: { ...policy, storageQueue: 5 } })
  expect(pass).toHaveValue('')
  expect(code).toHaveValue('')
})
