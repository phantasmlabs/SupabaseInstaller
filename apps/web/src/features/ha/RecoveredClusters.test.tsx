import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { fireEvent, render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { RecoveredClusters } from './RecoveredClusters'
import { json } from './haTestFixtures'

const data = { projectId: 'bee', systemId: '18446744073709551615', attempt: 'a'.repeat(32),
  manifestSHA256: 'b'.repeat(64), term: '45', controller: 'east', witness: 'remote', publicKey: 'e'.repeat(64) }

it('enrolls only public material and retires the reviewed revision', async () => {
  const user = userEvent.setup()
  const endpoint = '/api/ha/recoveries'
  let rows: object[] = []
  const fetcher = vi.fn(async (_path: string, init?: RequestInit) => {
    if (!init?.method) return json({ recoveries: rows })
    rows = [{ ...data, state: init.method === 'POST' ? 'degraded' : 'retired', primary: 'C', standbys: ['B'], revision: 3 }]
    return json(rows[0])
  })
  vi.stubGlobal('fetch', fetcher)
  render(<QueryClientProvider client={new QueryClient()}><RecoveredClusters /></QueryClientProvider>)
  await user.click(screen.getByText('Register a recovery'))
  const field = screen.getByLabelText('Public enrollment JSON')
  fireEvent.change(field, { target: { value: JSON.stringify({ ...data, key: 'private' }) } })
  expect(screen.getByRole('alert')).toHaveTextContent('Invalid enrollment')
  fireEvent.change(field, { target: { value: JSON.stringify(data) } })
  const register = screen.getByRole('button', { name: 'Register controller' })
  expect(register).toBeDisabled()
  await user.type(screen.getByLabelText('Type bee to register'), 'bee')
  await user.click(register)
  await screen.findByText('Primary C · Standbys B')
  const post = fetcher.mock.calls.find(([, init]) => init?.method === 'POST')!
  expect(post[0]).toBe(endpoint)
  expect(JSON.parse(String(post[1]?.body))).toEqual(data)
  await user.click(screen.getByRole('button', { name: 'Retire registration' }))
  await user.click(screen.getByRole('button', { name: 'Confirm retirement' }))
  await screen.findByText('retired')
  expect(screen.queryByText('Primary C · Standbys B')).toBeNull()
  expect(fetcher).toHaveBeenCalledWith(endpoint + '/bee?revision=3', expect.objectContaining({ method: 'DELETE' }))
})
