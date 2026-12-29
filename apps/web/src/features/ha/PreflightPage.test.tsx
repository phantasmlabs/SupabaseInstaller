import { fireEvent, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { canReserve, verifyReservation } from './useReservations'
import {
  allocationsPath, serversPath, inventory, json, missing, mount, path, report, reservation, reservationId, reservationsPath,
  stagesPath, verification, verifyPath,
} from './haTestFixtures'

const run = () => screen.getByRole('button', { name: 'Run preflight' })
const select = async (user: ReturnType<typeof userEvent.setup>, label: string, name: string | RegExp) => {
  await user.click(screen.getByRole('combobox', { name: label }))
  await user.click(await screen.findByRole('option', { name }))
}

it('keeps the standalone direct route closed without probing cluster inventory', () => {
  const fetcher = vi.fn()
  mount(fetcher)
  expect(screen.getByRole('heading', { name: 'Page not found' })).toBeVisible()
  expect(fetcher).not.toHaveBeenCalled()
})

it.each([undefined, false, true])('loads cluster project sources only for enabled sessions (%s)', async enabled => {
  const fetcher = vi.fn(async () => json({ projects: [], servers: [], allocations: [], recoveries: [] }))
  mount(fetcher, enabled, true)
  await screen.findByText('No projects yet')
  expect(screen.queryByRole('link', { name: 'Cluster preflight' })).toBeNull()
  expect(screen.getByRole('link', { name: 'New project' })).toHaveAttribute('href', '/projects/new')
  expect(fetcher).toHaveBeenCalledTimes(enabled ? 5 : 2)
})

it('binds node generations, roles, write paths, a matching local point and replica budgets to one read-only submission', async () => {
  const user = userEvent.setup()
  const job = { status: 'SUCCEEDED', scope: 'local', operationId: 'local-3', backup: {
    backupId: 'local-3', projectId: 'bee', scope: 'local', revision: 3, createdAt: report.recovery!.createdAt,
  } }
  const fetcher = vi.fn(async (url: RequestInfo | URL, init?: RequestInit) => {
    if (url === path) return json(init?.method === 'POST' ? report : inventory)
    if (url === '/api/projects/bee/backups') return json({ enabled: true, jobs: [job,
      { ...job, operationId: 'old', backup: { ...job.backup, backupId: 'old', revision: 2 } },
      { ...job, operationId: 'db', scope: '', backup: { ...job.backup, backupId: 'db', scope: '' } },
    ] })
    throw new Error('unexpected route')
  })
  mount(fetcher, true)
  expect(await screen.findByText('One primary, two standbys')).toBeVisible()
  expect(screen.getAllByText(/Capability set v2/)).toHaveLength(3)
  await select(user, 'Seat A', /node-b/)
  await user.click(screen.getByRole('checkbox', { name: 'Seat A Writer' }))
  await user.click(screen.getByRole('tab', { name: 'Routing' }))
  await user.type(screen.getByLabelText('Primary-only writer DNS'), 'writer.internal')
  await select(user, 'Management SQL', 'Fixed member')
  await user.click(screen.getByRole('tab', { name: 'Recovery' }))
  await select(user, 'Source project', 'bee-db')
  await user.click(await screen.findByRole('combobox', { name: 'Local recovery point' }))
  expect(screen.queryByRole('option', { name: /^(old|db) / })).not.toBeInTheDocument()
  await user.click(await screen.findByRole('option', { name: /local-3/ }))
  await user.click(screen.getByRole('checkbox', { name: /can wait for an eligible standby/ }))
  await user.click(screen.getByRole('tab', { name: 'Capacity' }))
  fireEvent.change(screen.getByLabelText('PostgREST seat A'), { target: { value: '3' } })
  await select(user, 'Functions connection path', 'Via Supavisor')
  await user.click(run())
  expect(await screen.findByText('Revise the PostgreSQL budget.')).toBeVisible()
  expect(screen.getByText('Verify recovery on independent hosts.')).toBeVisible()
  expect(screen.getByText('Production deployment locked')).toBeVisible()
  const results = within(screen.getByRole('region', { name: 'Capacity results' }))
  expect(results.getByText('Without zone-a')).toBeVisible()
  expect(results.getByText('-25')).toBeVisible()
  expect(results.getByText('-1')).toBeVisible()
  expect(results.getByText('PostgreSQL headroom').nextElementSibling).toHaveTextContent('-15')
  expect(results.getByText(/Local point local-3/)).toBeVisible()
  expect(results.getByText('e'.repeat(64))).toBeVisible()
  expect(screen.queryByRole('button', { name: /create|deploy|promote|migrate/i })).not.toBeInTheDocument()
  const posts = fetcher.mock.calls.filter(([, init]) => init?.method === 'POST')
  expect(posts).toHaveLength(1)
  expect(posts[0][0]).toBe(path)
  expect(new Headers(posts[0][1]?.headers).get('X-CSRF-Token')).toBe('csrf')
  const input = JSON.parse(String(posts[0][1]?.body))
  expect(input).toMatchObject({ mode: 'ha', allowWritePause: true, sourceProjectId: 'bee', recoveryPointId: 'local-3',
    ingress: { writerHost: 'writer.internal', management: 'member' } })
  expect(input.members[0]).toEqual({ nodeId: 'node-b', generation: 5, http: true, sql: true, writer: false })
  expect(input.services[1].replicas).toEqual([3, 1, 1])
  expect(input.services[4].path).toBe('pooler')
  fireEvent.change(screen.getByLabelText('Operations reserve'), { target: { value: '16' } })
  expect(screen.queryByRole('region', { name: 'Capacity results' })).not.toBeInTheDocument()
  expect(screen.getByText(/Plan changed/)).toBeVisible()
})

it('requires a new selection after rotation and never follows the replacement generation', async () => {
  const user = userEvent.setup()
  let rotated = false
  const fetcher = vi.fn(async () => json(rotated ? { ...inventory, nodes: [{ ...inventory.nodes[0], generation: 42 }] } : inventory))
  mount(fetcher, true)
  await screen.findByText('One primary, two standbys')
  await select(user, 'Seat A', /node-a/)
  rotated = true
  await user.click(screen.getByRole('button', { name: 'Refresh inventory' }))
  expect(await screen.findByText(/credential generation changed/)).toBeVisible()
  expect(run()).toBeDisabled()
  await select(user, 'Seat A', /node-a/)
  expect(run()).toBeEnabled()
  expect(fetcher).toHaveBeenCalledTimes(2)
})

it('supports an empty inventory and refuses any response that could imply deployment approval', async () => {
  const user = userEvent.setup()
  const fetcher = vi.fn(async (_url: RequestInfo | URL, init?: RequestInit) => json(init?.method === 'POST'
    ? { ...report, deploymentAllowed: true } : { ...inventory, nodes: [] }))
  mount(fetcher, true)
  expect(await screen.findByText(/No active nodes yet/)).toBeVisible()
  await user.click(run())
  expect(await screen.findByText('Preflight unavailable')).toBeVisible()
  expect(screen.queryByRole('region', { name: 'Capacity results' })).not.toBeInTheDocument()
  expect(fetcher).toHaveBeenCalledTimes(2)
})

it('dismisses late results after the plan changes while the check is running', async () => {
  const user = userEvent.setup()
  let finish: (value: Response) => void
  const fetcher = vi.fn(async (_url: RequestInfo | URL, init?: RequestInit) => {
    if (init?.method === 'POST') return new Promise<Response>(resolve => { finish = resolve })
    return json(inventory)
  })
  mount(fetcher, true)
  await screen.findByText('One primary, two standbys')
  await user.click(run())
  expect(screen.getByRole('button', { name: /Checking plan/ })).toBeDisabled()
  await user.click(screen.getByRole('checkbox', { name: 'Seat B HTTP' }))
  finish!(json(report))
  await waitFor(() => expect(run()).toBeEnabled())
  expect(screen.getByText(/Plan changed/)).toBeVisible()
  expect(screen.queryByRole('region', { name: 'Capacity results' })).not.toBeInTheDocument()
})

it('reserves a fresh plan only after explicit review, verifies all three seats and releases with CSRF', async () => {
  const item = reservation()
  const user = userEvent.setup()
  let held = false
  const fetcher = vi.fn(async (url: RequestInfo | URL, init?: RequestInit) => {
    if (url === path) return json(init?.method === 'POST' ? item.report : { ...inventory, example: item.plan })
    if (url === reservationsPath && init?.method === 'POST') {
      held = true
      return json(item, 201)
    }
    if (url === stagesPath) return json({ stages: [] })
    if (url === allocationsPath) return json({ allocations: [] })
    if (url === serversPath) return json({ servers: [] })
    if (url === reservationsPath) return json({ reservations: held ? [item] : [] })
    if (url === verifyPath) return json(verification(item))
    if (url === reservationsPath + '/' + reservationId && init?.method === 'DELETE') {
      held = false
      return new Response(null, { status: 204 })
    }
    throw new Error('unexpected route')
  })
  mount(fetcher, true)
  await screen.findByText('One primary, two standbys')
  expect(screen.queryByRole('button', { name: 'Reserve for 15 min' })).toBeNull()
  await user.click(run())
  const reserve = await screen.findByRole('button', { name: 'Reserve for 15 min' })
  expect(fetcher.mock.calls.map(([url]) => url)).toEqual([path, path])
  expect(screen.getByText(/A new project can reserve/)).toBeVisible()
  await user.click(reserve)
  const panel = within(await screen.findByRole('region', { name: 'Reservations' }))
  expect(await panel.findByText(/Production|production deployment/)).toBeVisible()
  expect(panel.getByText(/2 idle cores · 4 GiB free memory · 50 GiB free disk/)).toBeVisible()
  expect(panel.getByText(/250 PostgreSQL slots · 135 spare/)).toBeVisible()
  const seatB = within(panel.getByRole('region', { name: 'Reserved seat B' }))
  expect(seatB.getByText('Seat B · node-b')).toBeVisible()
  expect(seatB.getByText('Session SQL 8001')).toBeVisible()
  expect(seatB.queryByText('Writer 8003')).toBeNull()
  const seatC = within(panel.getByRole('region', { name: 'Reserved seat C' }))
  expect(seatC.queryByText('Session SQL 8001')).toBeNull()
  expect(seatC.getByText('Writer 8003')).toBeVisible()
  expect(seatC.getByText(/PostgREST × 1/)).toBeVisible()
  expect(panel.queryByRole('button', { name: /Download/ })).toBeNull()
  await user.click(panel.getByRole('button', { name: 'Verify again' }))
  expect(await panel.findByText('Reservation verified')).toBeVisible()
  expect(panel.getAllByText('Verified')).toHaveLength(3)
  expect(panel.getByText(/For an isolated database lab only/)).toBeVisible()
  const click = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => {})
  const makeURL = vi.fn(() => 'blob:preview')
  vi.stubGlobal('URL', class extends URL { static createObjectURL = makeURL; static revokeObjectURL = vi.fn() })
  try {
    await user.click(panel.getByRole('button', { name: 'Download preview JSON' }))
    expect(makeURL).toHaveBeenCalledWith(expect.objectContaining({ type: 'application/json' }))
    expect(click).toHaveBeenCalledTimes(1)
  } finally {
    click.mockRestore()
  }
  await user.click(panel.getByRole('button', { name: 'Release' }))
  expect(await panel.findByText('No active reservations.')).toBeVisible()
  expect(panel.queryByText('Reservation verified')).toBeNull()
  const mutations = fetcher.mock.calls.filter(([url, init]) => url !== path && init?.method)
  expect(mutations.map(([url, init]) => [url, init?.method])).toEqual([
    [reservationsPath, 'POST'], [verifyPath, 'POST'], [reservationsPath + '/' + reservationId, 'DELETE'],
  ])
  expect(JSON.parse(String(mutations[0][1]?.body))).toEqual(item.plan)
  expect(mutations[1][1]?.body).toBeUndefined()
  for (const [, init] of mutations) expect(new Headers(init?.headers).get('X-CSRF-Token')).toBe('csrf')
})

it('loads an existing plan without changing its generation and requires a new preflight before another reservation', async () => {
  const item = reservation(true)
  const user = userEvent.setup()
  const fetcher = vi.fn(async (url: RequestInfo | URL, init?: RequestInit) => {
    if (url === path) return json(init?.method === 'POST' ? item.report : inventory)
    if (url === reservationsPath && init?.method === 'POST') {
      return json({ error: { code: 'HA_RESERVATION_CONFLICT', message: 'Ports are already reserved.' } }, 409)
    }
    if (url === stagesPath) return json({ stages: [] })
    if (url === allocationsPath) return json({ allocations: [] })
    if (url === serversPath) return json({ servers: [] })
    if (url === reservationsPath) return json({ reservations: [item, { ...item, id: 'expired', expiresAt: new Date(0).toISOString() }] })
    throw new Error('unexpected route')
  })
  mount(fetcher, true)
  await user.click(screen.getByRole('button', { name: 'View reservations' }))
  await user.click(await screen.findByRole('button', { name: /api.example.com/ }))
  expect(screen.getByText(/Source project bee/)).toBeVisible()
  await user.click(screen.getByRole('button', { name: 'Load plan' }))
  expect(screen.getByText(/Loaded the reserved plan/)).toBeVisible()
  expect(screen.getByRole('combobox', { name: 'Seat A' })).toHaveTextContent('node-a')
  expect(screen.getByRole('checkbox', { name: 'Seat B Writer' })).not.toBeChecked()
  expect(screen.queryByRole('button', { name: 'Reserve for 15 min' })).toBeNull()
  await user.click(run())
  await user.click(await screen.findByRole('button', { name: 'Reserve for 15 min' }))
  expect(await screen.findByText('Ports are already reserved.')).toBeVisible()
  const posts = fetcher.mock.calls.filter(([, init]) => init?.method === 'POST')
  expect(posts).toHaveLength(2)
  expect(JSON.parse(String(posts[0][1]?.body))).toEqual(item.plan)
  await user.click(screen.getByRole('checkbox', { name: 'Seat A HTTP' }))
  expect(screen.queryByRole('button', { name: 'Reserve for 15 min' })).toBeNull()
  expect(screen.queryByText('Ports are already reserved.')).toBeNull()
})

it('keeps per-member failures visible and clears verification on a failed retry', async () => {
  const user = userEvent.setup()
  const item = reservation()
  const failed = verification(item)
  failed.verified = false
  failed.members[0].verified = false
  failed.members[0].message = 'Update this Agent.'
  let count = 0
  mount(async url => {
    if (url === path) return json(inventory)
    if (url === stagesPath) return json({ stages: [] })
    if (url === allocationsPath) return json({ allocations: [] })
    if (url === serversPath) return json({ servers: [] })
    if (url === reservationsPath) return json({ reservations: [item] })
    if (url === verifyPath) return ++count === 1 ? json(failed) : json({ error: { message: 'Reservation expired.' } }, 404)
    return json({ error: { message: 'Unable to release this reservation.' } }, 409)
  }, true)
  await user.click(screen.getByRole('button', { name: 'View reservations' }))
  await user.click(await screen.findByRole('button', { name: /api.example.com/ }))
  const verify = screen.getByRole('button', { name: 'Verify again' })
  await user.click(verify)
  expect(await screen.findByText('Verification failed')).toBeVisible()
  expect(within(screen.getByRole('region', { name: 'Reserved seat C' })).getByText(/Update this Agent/)).toBeVisible()
  expect(screen.queryByRole('button', { name: /Download/ })).toBeNull()
  await user.click(verify)
  expect(await screen.findByText('Reservation expired.')).toBeVisible()
  expect(screen.queryByText('Verification failed')).toBeNull()
  await user.click(screen.getByRole('button', { name: 'Release' }))
  expect(await screen.findByText('Unable to release this reservation.')).toBeVisible()
  expect(screen.getByText('Seat A · node-a')).toBeVisible()
})

it('permits only the exact fresh-project exception or matched migration evidence on three usable generations', () => {
  const { plan, report: fresh } = reservation()
  const migration = reservation(true)
  expect(canReserve(plan, fresh)).toBe(true)
  expect(canReserve(migration.plan, migration.report)).toBe(true)
  expect(canReserve({ ...plan, sourceProjectId: 'bee' }, fresh)).toBe(false)
  expect(canReserve({ ...plan, recoveryPointId: 'local-3' }, fresh)).toBe(false)
  expect(canReserve(plan, { ...fresh, issues: [missing, missing] })).toBe(false)
  expect(canReserve(plan, { ...fresh, issues: [missing, ...report.issues] })).toBe(false)
  expect(canReserve(plan, { ...fresh, issues: report.issues })).toBe(false)
  expect(canReserve(migration.plan, { ...migration.report, issues: [missing] })).toBe(false)
  expect(canReserve(migration.plan, { ...migration.report, recovery: undefined })).toBe(false)
  expect(canReserve(plan, { ...fresh, members: fresh.members.slice(0, 2) })).toBe(false)
  expect(canReserve(plan, { ...fresh, members: fresh.members.map(m => ({ ...m, generation: 99 })) })).toBe(false)
  expect(canReserve(plan, { ...fresh, members: fresh.members.map(m => ({ ...m, usable: false })) })).toBe(false)
})

it('does not accept a partial, mismatched or unlocked verification', async () => {
  const item = reservation()
  const data = verification(item)
  const [c, b, a] = data.members
  const fetcher = vi.fn()
    .mockResolvedValueOnce(json({ ...data, members: [a, b] }))
    .mockResolvedValueOnce(json({ ...data, members: [a, b, { ...c, nodeId: b.nodeId }] }))
    .mockResolvedValueOnce(json({ ...data, members: [a, b, { ...c, ports: { writer: 8002 } }] }))
    .mockResolvedValueOnce(json({ ...data, report: { ...data.report, deploymentAllowed: true } }))
  vi.stubGlobal('fetch', fetcher)
  await expect(verifyReservation(item)).rejects.toThrow(/Incomplete/)
  await expect(verifyReservation(item)).rejects.toThrow(/does not match/)
  await expect(verifyReservation(item)).rejects.toThrow(/allocation changed/)
  await expect(verifyReservation(item)).rejects.toThrow(/Unexpected release status/)
})
