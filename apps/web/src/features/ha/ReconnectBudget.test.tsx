import { fireEvent, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { inventory, json, mount, path, reservation, reservationsPath } from './haTestFixtures'
import type { Report } from './types'

const budget = () => within(screen.getByRole('region', { name: 'Reconnect budget' }))
const backend = () => within(screen.getByRole('region', { name: 'PostgreSQL backends' }))
const pool = (domain: string) => within(screen.getByRole('region', { name: 'Supavisor without ' + domain }))
const slider = () => screen.getByRole('slider', { name: 'Old clients still connected' })
const wave = 'Full reconnect waves'
const example = { backendPeak: 211, backendBatch: 15, backendWaves: 15, poolPeak: 132 }

function domain(name: string, survivingCapacity: number, overlapSlots: number, waves: number) {
  return {
    domain: name, survivingMembers: 2, http: 2, sql: 2, writer: 2, serviceMargins: { postgrest: 0 },
    poolMargin: survivingCapacity - example.poolPeak, poolReconnect: { survivingCapacity, overlapSlots, waves },
  }
}

async function check(patch: Partial<Report> = {}) {
  const item = reservation()
  const report: Report = {
    ...item.report,
    connections: { ...item.report.connections, steady: 162, overlap: 49, headroom: 14, poolClients: 132, poolCapacity: 300 },
    reconnectPlan: example,
    domainLoss: [domain('zone-a', 200, 68, 2), domain('zone-b', 165, 33, 4), domain('zone-c', 300, 132, 1)],
    ...patch,
  }
  const fetcher = vi.fn(async (url: RequestInfo | URL, init?: RequestInit) => {
    if (url === path) return json(init?.method === 'POST' ? report : { ...inventory, example: item.plan })
    if (url === reservationsPath && init?.method === 'POST') return json({ error: { message: 'Already reserved.' } }, 409)
    throw new Error('unexpected request')
  })
  const user = userEvent.setup()
  mount(fetcher, true)
  await user.click(await screen.findByRole('button', { name: 'Run preflight' }))
  await screen.findByRole('region', { name: 'Capacity results' })
  return { user, fetcher, plan: item.plan }
}

it('models old Supavisor clients locally without changing PostgreSQL waves, admission or the saved plan', async () => {
  const { fetcher, user, plan } = await check()
  expect(budget().getByText(/retry application writes/)).toBeVisible()
  expect(backend().getByText('Peak backends').nextElementSibling).toHaveTextContent(/^211$/)
  expect(backend().getByText('Backends per wave').nextElementSibling).toHaveTextContent(/^15$/)
  expect(backend().getByText(wave).nextElementSibling).toHaveTextContent(/^15$/)
  expect(budget().getByText(/“Drain first” applies only when all 132 new clients connect at once/)).toBeVisible()
  expect(budget().getByText(/“Full reconnect waves” assumes each batch closes the old connections it replaces before the next batch starts/)).toBeVisible()
  expect(slider()).toHaveAccessibleDescription(/close beforehand.*before the next batch starts/)
  expect(slider()).toHaveAttribute('aria-valuetext', '100% · 132 of 132 clients')
  expect(pool('zone-a').getByText('Surviving slots').nextElementSibling).toHaveTextContent(/^200$/)
  expect(pool('zone-a').getByText('Old clients allowed').nextElementSibling).toHaveTextContent(/^68$/)
  expect(pool('zone-a').getByText(wave).nextElementSibling).toHaveTextContent(/^2$/)
  expect(pool('zone-a').getByText('Drain first').nextElementSibling).toHaveTextContent(/^64$/)
  expect(pool('zone-b').getByText('Drain first').nextElementSibling).toHaveTextContent(/^99$/)
  expect(pool('zone-c').getByText('Drain first').nextElementSibling).toHaveTextContent(/^0$/)
  fireEvent.change(slider(), { target: { value: '52' } })
  expect(slider()).toHaveAttribute('aria-valuetext', '52% · 69 of 132 clients')
  expect(pool('zone-a').getByText('Drain first').nextElementSibling).toHaveTextContent(/^1$/)
  expect(pool('zone-b').getByText('Drain first').nextElementSibling).toHaveTextContent(/^36$/)
  fireEvent.change(slider(), { target: { value: '0' } })
  expect(pool('zone-a').getByText('Drain first').nextElementSibling).toHaveTextContent(/^0$/)
  expect(pool('zone-b').getByText(wave).nextElementSibling).toHaveTextContent(/^4$/)
  expect(backend().getByText(wave).nextElementSibling).toHaveTextContent(/^15$/)
  expect(fetcher.mock.calls.map(([url]) => url)).toEqual([path, path])
  await user.click(screen.getByRole('button', { name: 'Reserve for 15 min' }))
  await screen.findByText('Already reserved.')
  expect(fetcher).toHaveBeenCalledTimes(3)
  expect(JSON.parse(String(fetcher.mock.calls[2][1]?.body))).toEqual(plan)
})

it('keeps zero budgets, missing routes and capacity deficits visible even after all old clients drain', async () => {
  await check({
    reconnectPlan: { ...example, backendBatch: 0, backendWaves: 0 },
    domainLoss: [
      domain('no-space', 132, 0, 0), domain('short', 101, 0, 0),
      { ...domain('unreachable', 300, 0, 0), sql: 0, writer: 0, survivingMembers: 1 },
    ],
  })
  expect(backend().getByText(/No backend batch available/)).toBeVisible()
  expect(backend().getByText(wave).nextElementSibling).toHaveTextContent('—')
  expect(pool('no-space').getByText('Drain first').nextElementSibling).toHaveTextContent(/^132$/)
  expect(pool('short').getByText('Drain first').nextElementSibling).toHaveTextContent(/^132$/)
  expect(pool('unreachable').getByText('Drain first').nextElementSibling).toHaveTextContent(/^132$/)
  fireEvent.change(slider(), { target: { value: '0' } })
  expect(pool('no-space').getByText(/No overlap available/)).toBeVisible()
  expect(pool('short').getByText(/peak demand exceeds capacity by 31/)).toBeVisible()
  expect(pool('unreachable').getByText(/Restore quorum/)).toBeVisible()
  for (const zone of ['no-space', 'short', 'unreachable']) {
    expect(pool(zone).getByText(wave).nextElementSibling).toHaveTextContent('—')
    expect(pool(zone).getByText('Drain first').nextElementSibling).toHaveTextContent(/^0$/)
  }
})

it('leaves old reports unchanged when the Manager has no reconnect estimates', async () => {
  await check({ reconnectPlan: undefined, domainLoss: [{ ...domain('legacy', 132, 0, 0), poolReconnect: undefined }] })
  expect(screen.queryByRole('region', { name: 'Reconnect budget' })).toBeNull()
  expect(screen.getByText('Without legacy')).toBeVisible()
  expect(screen.getByText('Pool client margin')).toBeVisible()
})

it('does not infer a zero budget from a missing per-domain estimate', async () => {
  await check({ domainLoss: [
    { ...domain('legacy', 132, 0, 0), poolReconnect: undefined }, domain('zone-b', 165, 33, 4),
  ] })
  expect(budget().getByText(/Supavisor without legacy · Estimate unavailable/)).toBeVisible()
  expect(pool('zone-b').getByText(wave).nextElementSibling).toHaveTextContent(/^4$/)
  expect(budget().queryByText(/No overlap available/)).toBeNull()
})

it('keeps backend estimates when the plan has no pooled clients', async () => {
  await check({ reconnectPlan: { ...example, poolPeak: 0 }, domainLoss: [domain('zone-a', 200, 0, 0)] })
  expect(budget().getByText('No pooled client demand in this plan.')).toBeVisible()
  expect(backend().getByText(wave).nextElementSibling).toHaveTextContent(/^15$/)
  expect(screen.queryByRole('slider')).toBeNull()
})

it('discards the local scenario on a plan edit and starts the next check at full overlap', async () => {
  const { user } = await check()
  fireEvent.change(slider(), { target: { value: '10' } })
  await user.click(screen.getByRole('checkbox', { name: 'Seat A HTTP' }))
  expect(screen.queryByRole('region', { name: 'Reconnect budget' })).toBeNull()
  await user.click(screen.getByRole('button', { name: 'Run preflight' }))
  await screen.findByRole('region', { name: 'Reconnect budget' })
  expect(slider()).toHaveValue('100')
})
