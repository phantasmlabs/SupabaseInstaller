import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { render, screen } from '@testing-library/react'
import { ElasticPanel } from './ElasticPanel'

function mount(enabled: boolean, stale = false) {
  const client = new QueryClient()
  client.setQueryData(['session'], { elastic: enabled })
  const fetcher = vi.fn(async () => Response.json({
    namespace: 'lab', application: 'shop', cluster: 'alpha', at: 1234, stale,
    pending: 1, signal: 'up', reason: 'insufficient scheduling capacity',
    services: [{role: 'rest', ready: 1, desired: 2, managed: true, rps: null}],
    nodes: [{name: 'worker-a', ready: true, control: false, schedulable: true}],
    connections: {budget: 120, required: 108, pool: 8},
    database: {pool: 'store', primary: 'store-b', replicas: ['store-a'], phase: 'rebuild', failures: 0},
    events: [{at: 100, action: 'promoted', node: 'store-b', source: 'database'}],
  }))
  vi.stubGlobal('fetch', fetcher)
  render(<QueryClientProvider client={client}><ElasticPanel /></QueryClientProvider>)
  return fetcher
}

it('does not query on standalone', () => {
  expect(mount(false)).not.toHaveBeenCalled()
  expect(screen.queryByText('Elastic capacity')).not.toBeInTheDocument()
})

it('shows demand, missing metrics, budgets and journal history', async () => {
  mount(true)
  expect(await screen.findByText('More capacity requested')).toBeInTheDocument()
  expect(screen.getByText('Unavailable')).toBeInTheDocument()
  expect(screen.getByText(/108 of 120/)).toBeInTheDocument()
  expect(screen.getByText(/promoted/)).toBeInTheDocument()
  expect(screen.getByText(/Recovery phase rebuild/)).toBeInTheDocument()
})

it('hides stale capacity signals', async () => {
  mount(true, true)
  expect(await screen.findByRole('alert')).toHaveTextContent('Historical snapshot')
  expect(screen.queryByText('More capacity requested')).not.toBeInTheDocument()
})
