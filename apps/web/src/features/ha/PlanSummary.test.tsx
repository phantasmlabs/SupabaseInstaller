import { fireEvent, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { inventory, json, mount, path, report, reservation } from './haTestFixtures'
import { seats, type SeatCapacity } from './types'

const rows: SeatCapacity[] = inventory.nodes.map((node, i) => ({
  seat: seats[i], nodeId: node.id, usable: i < 2, replicas: 6, backend: 105, poolClients: 12, poolCapacity: i < 2 ? 100 : 0,
  resources: i < 2 ? { cpuMilliSpare: 125, memoryMiBSpare: -128, diskGiBSpare: 0 } : undefined,
}))

function preview(capacityBySeat?: SeatCapacity[], example = reservation(true).plan) {
  const fetcher = vi.fn(async (url: RequestInfo | URL, init?: RequestInit) => {
    if (url === path) return json(init?.method === 'POST' ? { ...report, capacityBySeat } : { ...inventory, example })
    if (url === '/api/projects/bee/backups') return json({ enabled: true, jobs: [] })
    throw new Error('Unexpected request')
  })
  mount(fetcher, true)
  return () => fetcher.mock.calls.filter(([, init]) => init?.method && init.method !== 'GET')
}

test('reviews the edited plan without submitting until the operator requests a check', async () => {
  const writes = preview(rows)
  const user = userEvent.setup()
  for (const step of ['Routing', 'Recovery', 'Capacity']) {
    await user.click(await screen.findByRole('button', { name: 'Next · ' + step }))
  }
  fireEvent.change(screen.getByLabelText('PostgREST seat A'), { target: { value: '3' } })
  await user.click(screen.getByRole('button', { name: 'Next · Summary' }))
  const summary = within(screen.getByRole('region', { name: 'Draft summary' }))
  expect(summary.getByText('Failure domains · 3 of 3')).toBeVisible()
  expect(summary.getByText(/Writer · writer.internal:8003 · A, C/)).toBeVisible()
  expect(summary.getByText('bee-db · Revision 3 · local-3')).toBeVisible()
  expect(summary.getByText(/2 idle cores/)).toBeVisible()
  const service = summary.getByRole('row', { name: /PostgREST/ })
  expect(within(service).getAllByRole('cell')[1]).toHaveTextContent('3')
  await user.click(summary.getByRole('button', { name: 'Edit capacity' }))
  expect(screen.getByLabelText('PostgREST seat A')).toHaveValue(3)
  await user.click(screen.getByRole('button', { name: 'Back' }))
  expect(screen.getByRole('tab', { name: 'Recovery' })).toHaveAttribute('aria-selected', 'true')
  await user.click(screen.getByRole('tab', { name: 'Summary' }))
  expect(writes()).toHaveLength(0)
  await user.click(screen.getByRole('button', { name: 'Run preflight' }))
  const capacity = within(await screen.findByRole('table', { name: 'Seat capacity' }))
  expect(capacity.getAllByText('-128')).toHaveLength(2)
  expect(capacity.getAllByText('+125')).toHaveLength(2)
  expect(capacity.getByRole('row', { name: /node-c · Unavailable/ })).toHaveTextContent('Resource sample unavailable')
  expect(writes()).toHaveLength(1)
  expect(writes()[0][0]).toBe(path)
  expect(JSON.parse(String(writes()[0][1]?.body)).services[1].replicas).toEqual([3, 1, 1])
  expect(screen.queryByRole('button', { name: /deploy|create cluster/i })).toBeNull()
})

test('shows stale seat assignments in the draft and keeps preflight blocked', async () => {
  const plan = reservation().plan
  plan.members[0].generation++
  preview(undefined, plan)
  await userEvent.click(await screen.findByRole('tab', { name: 'Summary' }))
  expect(screen.getByText(/node-a · Reselect this node/)).toBeVisible()
  expect(screen.getByText('Failure domains · 2 of 3')).toBeVisible()
  expect(screen.getByRole('button', { name: 'Run preflight' })).toBeDisabled()
})

test('rejects capacity rows for a different assignment', async () => {
  preview([rows[1], rows[0], rows[2]])
  await userEvent.click(await screen.findByRole('button', { name: 'Run preflight' }))
  expect(await screen.findByText('Preflight unavailable')).toBeVisible()
  expect(screen.queryByRole('table', { name: 'Seat capacity' })).toBeNull()
})
