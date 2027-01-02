import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import { ComputePanel } from './ComputePanel'

const snapshot = {
  application: 'shop', namespace: 'private', revision: 0, operation: 'test', paused: false, cloud: true,
  purchases: true, minNodes: 1, maxNodes: 3, ceiling: 4, monthly: 20000, monthlyCeiling: 30000,
  reserved: 1000, month: '2026-12', workers: 1, events: [], pending: '',
}

function mount(enabled: boolean, pending = '', overrides = {}) {
  const client = new QueryClient()
  client.setQueryData(['session'], {compute: enabled})
  const fetcher = vi.fn(async (_url: string, init: RequestInit) =>
    Response.json({ ...snapshot, pending, paused: init.method === 'POST', ...overrides }))
  vi.stubGlobal('fetch', fetcher)
  render(<QueryClientProvider client={client}><ComputePanel /></QueryClientProvider>)
  return fetcher
}

it('does not request the optional controller by default', () => {
  expect(mount(false)).not.toHaveBeenCalled()
})

it('pins pause to the displayed operation and revision', async () => {
  const fetcher = mount(true)
  fireEvent.click(await screen.findByText('Pause scaling'))
  expect(await screen.findByText('Resume scaling')).toBeInTheDocument()
  expect(JSON.parse(String(fetcher.mock.calls[1][1].body))).toEqual({action:'pause',operation:'test',revision:0})
})

it('sends currency as integer cents', async () => {
  const fetcher = mount(true)
  fireEvent.change(await screen.findByLabelText('Monthly limit (CNY)'), {target:{value:'76.56'}})
  fireEvent.click(screen.getByText('Save limits'))
  await waitFor(() => expect(fetcher).toHaveBeenCalledTimes(2))
  expect(JSON.parse(String(fetcher.mock.calls[1][1].body))).toMatchObject({action:'limits',monthly:7656,maxNodes:3})
})

it('disables changes to limits during a purchase', async () => {
  mount(true, 'creating')
  expect(await screen.findByText('Save limits')).toBeDisabled()
})

const options = {
  template: 'default', paused: true, workers: 0, currency: 'CNY',
  templates: ['default', 'large'].map(label => ({label, zone:'cn-hangzhou-i', maxHourlyCents:100})),
}

it('sends only the approved label and revision identifiers', async () => {
  const fetcher = mount(true, '', options)
  fireEvent.change(await screen.findByRole('combobox'), {target:{value:'large'}})
  fireEvent.click(screen.getByText('Apply template'))
  await waitFor(() => expect(fetcher).toHaveBeenCalledTimes(2))
  expect(JSON.parse(String(fetcher.mock.calls[1][1].body))).toEqual({
    action:'template', template:'large', operation:'test', revision:0,
  })
})

it('locks configuration while managed workers exist', async () => {
  mount(true, '', {...options, workers:1})
  expect(await screen.findByRole('combobox')).toBeDisabled()
})

it('only revokes purchases for the reviewed controller after confirmation', async () => {
  const fetcher = mount(true)
  fireEvent.click(await screen.findByText('Revoke purchases'))
  expect(await screen.findByRole('alertdialog')).toHaveTextContent(/remain billable/)
  fireEvent.click(screen.getByText('Cancel'))
  expect(fetcher).toHaveBeenCalledTimes(1)
  fireEvent.click(screen.getByText('Revoke purchases'))
  fireEvent.click(screen.getByText('Revoke authorization'))
  await waitFor(() => expect(fetcher).toHaveBeenCalledTimes(2))
  expect(JSON.parse(String(fetcher.mock.calls[1][1].body))).toEqual({action:'revoke',operation:'test',revision:0})
})
