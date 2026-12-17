import { act, fireEvent, render, screen } from '@testing-library/react'
import { FunctionToken } from './FunctionToken'

const token = 'test.payload.signature'
const response = (ms = 300_000) => Response.json({ token, expiresAt: new Date(Date.now() + ms).toISOString() })
const click = (name: string) => fireEvent.click(screen.getByRole('button', { name }))
function submit() {
  fireEvent.change(screen.getByLabelText('Administrator password'), { target: { value: 'secret' } })
  click('Confirm and issue token')
}
function setup() {
  const fetch = vi.fn<typeof globalThis.fetch>()
  vi.stubGlobal('fetch', fetch)
  const view = render(<FunctionToken serverId="server-a" />)
  click('Get temporary JWT')
  return { fetch, view }
}

it('requests a token only after confirmation and clears it when closed', async () => {
  const { fetch } = setup()
  expect(screen.getByText(/project-wide anon permissions/)).toBeVisible()
  expect(fetch).not.toHaveBeenCalled()
  fetch.mockResolvedValue(response())
  submit()
  expect(await screen.findByLabelText('Bearer token')).toHaveValue(token)
  expect(fetch).toHaveBeenCalledWith('/api/ha/servers/server-a/functions/token',
    expect.objectContaining({ method: 'POST', cache: 'no-store', body: JSON.stringify({ password: 'secret' }) }))
  click('Close')
  expect(screen.queryByDisplayValue(token)).toBeNull()
  click('Get temporary JWT')
  expect(screen.getByLabelText('Administrator password')).toHaveValue('')
  expect(fetch).toHaveBeenCalledTimes(1)
})

it('discards late replies after changing servers', async () => {
  const { fetch, view } = setup()
  let finish!: (value: Response) => void
  fetch.mockReturnValue(new Promise(resolve => { finish = resolve }))
  submit()
  expect(screen.getByLabelText('Administrator password')).toHaveValue('')
  view.rerender(<FunctionToken serverId="server-b" />)
  expect(fetch.mock.calls[0][1]?.signal?.aborted).toBe(true)
  await act(async () => finish(response()))
  click('Get temporary JWT')
  expect(screen.queryByDisplayValue(token)).toBeNull()
})

it('clears an expired token without exposing private server errors', async () => {
  const { fetch } = setup()
  fetch.mockResolvedValueOnce(Response.json({ error: { message: 'private-detail' } }, { status: 403 }))
    .mockResolvedValueOnce(response(-100))
  submit()
  await screen.findByRole('alert')
  expect(screen.queryByText(/private-detail/)).toBeNull()
  submit()
  await screen.findByRole('alert')
  expect(screen.queryByDisplayValue(token)).toBeNull()
  vi.useFakeTimers()
  try {
    fetch.mockImplementationOnce(async () => response())
    await act(async () => submit())
    expect(screen.getByLabelText('Bearer token')).toHaveValue(token)
    await act(async () => { await vi.advanceTimersByTimeAsync(300_000) })
    expect(screen.queryByDisplayValue(token)).toBeNull()
    expect(screen.getByRole('alert')).toHaveTextContent('expired')
  } finally {
    vi.useRealTimers()
  }
})
