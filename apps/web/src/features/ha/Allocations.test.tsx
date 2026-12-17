import { screen, waitFor, within } from '@testing-library/react'
import {
  allocationsPath, json, reservation, reservationId, setupAllocation as setup, stage, stageId, stagesPath,
} from './haTestFixtures'
import { canAllocate } from './useAllocations'

const cleanupPath = stagesPath + '/' + stageId
const allocatePath = cleanupPath + '/allocate'
const releasePath = allocationsPath + '/' + reservationId
const verifyPath = releasePath + '/verify'
const panel = () => within(screen.getByRole('region', { name: 'Persistent allocations' }))
const button = (name: string) => screen.getByRole('button', { name })
const failed = () => json({ error: { message: 'Unable to confirm the request.' } }, 503)

it.each([201, 200])('confirms allocation and release, reconciling all records after an HTTP %i response', async status => {
  const { user, data, allocation, commit, open, writes, readCounts } = setup()
  data.respond = url => {
    if (url === allocatePath) {
      commit()
      return json(allocation, status)
    }
    if (url === releasePath) {
      data.allocations = []
      return new Response(null, { status: 204 })
    }
    throw new Error('unexpected route')
  }
  await screen.findByText('One primary, two standbys')
  expect(readCounts()).toEqual([0, 0, 0])
  await open()
  await user.click(await screen.findByRole('button', { name: 'Allocate resources' }))
  expect(screen.getByRole('alertdialog', { name: 'Keep this allocation until released?' })).toHaveTextContent(/without an expiry date/)
  expect(screen.getByRole('alertdialog')).toHaveTextContent(/starts no project and automatically cleans up/)
  await user.click(button('Cancel'))
  expect(writes()).toHaveLength(0)
  await user.click(button('Allocate resources'))
  await user.click(button('Confirm allocation'))
  expect(await panel().findByText(allocation.scope)).toBeVisible()
  expect(readCounts()).toEqual([2, 2, 2])
  expect(screen.getByText('No active reservations.')).toBeVisible()
  expect(screen.getByText('No staged configurations.')).toBeVisible()
  expect(panel().getByText(allocation.configSha256)).toBeVisible()
  expect(panel().getByText(/No expiry/)).toBeVisible()
  const seatB = within(panel().getByRole('region', { name: 'Allocated seat B' }))
  expect(seatB.getByText('Seat B · node-b')).toBeVisible()
  expect(seatB.getByText('2 CPU cores · 4 GiB memory · 50 GiB disk')).toBeVisible()
  expect(seatB.getByText('Session SQL 8001')).toBeVisible()
  expect(seatB.queryByText('Writer 8003')).toBeNull()
  expect(seatB.getByText('b'.repeat(64))).toBeVisible()
  await user.click(button('Release allocation'))
  expect(screen.getByRole('alertdialog', { name: 'Release this allocation?' })).toHaveTextContent('Projects and data will stay unchanged.')
  await user.click(button('Cancel'))
  expect(writes()).toHaveLength(1)
  await user.click(button('Release allocation'))
  await user.click(button('Confirm release'))
  expect(await panel().findByText('No persistent allocations.')).toBeVisible()
  expect(readCounts()).toEqual([3, 3, 3])
  expect(writes().map(([url, init]) => [url, init?.method])).toEqual([[allocatePath, 'POST'], [releasePath, 'DELETE']])
  for (const [, init] of writes()) {
    expect(init?.body).toBeUndefined()
    expect(new Headers(init?.headers).get('X-CSRF-Token')).toBe('csrf')
    expect(init?.credentials).toBe('include')
  }
})

it('preserves pending cleanup after a lost acknowledgement and checks for a committed release after an error', async () => {
  const { user, data, allocation, commit, open, writes, readCounts } = setup()
  data.respond = url => {
    if (url === allocatePath) {
      commit(true)
      throw new TypeError('Lost response.')
    }
    if (url === cleanupPath) {
      data.stages = []
      return new Response(null, { status: 204 })
    }
    if (url === releasePath) data.allocations = []
    return failed()
  }
  await open()
  await user.click(await screen.findByRole('button', { name: 'Allocate resources' }))
  await user.click(button('Confirm allocation'))
  expect(await panel().findByText('Allocation could not be confirmed')).toBeVisible()
  expect(panel().getByText(/request may have completed/)).toBeVisible()
  expect(panel().getByText(allocation.scope)).toBeVisible()
  expect(readCounts()).toEqual([2, 2, 2])
  expect(button('Release allocation')).toBeDisabled()
  expect(button('Recheck allocation')).toBeDisabled()
  expect(panel().getByRole('link', { name: 'staged file cleanup' })).toHaveAttribute('href', '#stage-' + stageId)
  await user.click(button('Retry cleanup'))
  await waitFor(() => expect(button('Release allocation')).toBeEnabled())
  await user.click(button('Release allocation'))
  await user.click(button('Confirm release'))
  expect(await panel().findByText('Release could not be confirmed')).toBeVisible()
  expect(panel().getByText('No persistent allocations.')).toBeVisible()
  expect(readCounts()).toEqual([3, 3, 3])
  expect(writes().map(([url]) => url)).toEqual([allocatePath, cleanupPath, releasePath])
})

it('disables release and recheck on unknown cleanup or allocation status, even with a cached allocation', async () => {
  const { user, data, open, commit, writes } = setup()
  commit()
  data.unavailable = stagesPath
  await open()
  await screen.findByText('Staging status unavailable')
  expect(button('Release allocation')).toBeDisabled()
  expect(button('Recheck allocation')).toBeDisabled()
  data.unavailable = allocationsPath
  await user.click(button('Refresh stages'))
  await waitFor(() => expect(button('Release allocation')).toBeEnabled())
  await user.click(button('Refresh allocations'))
  await screen.findByText('Allocations unavailable')
  expect(button('Release allocation')).toBeDisabled()
  expect(button('Recheck allocation')).toBeDisabled()
  expect(writes()).toHaveLength(0)
})

it('rechecks only the selected allocation on request and drops a prior success on mismatch or failure', async () => {
  const { user, data, allocation, commit, open, writes, readCounts } = setup()
  commit()
  data.respond = () => json(allocation)
  await open()
  await user.click(await screen.findByRole('button', { name: 'Recheck allocation' }))
  expect(await panel().findByText(/Allocation verified at/)).toBeVisible()
  for (const changed of [{ configSha256: 'c'.repeat(64) }, { id: 'd'.repeat(32) }]) {
    data.respond = () => json({ ...allocation, ...changed })
    await user.click(button('Recheck allocation'))
    expect(await panel().findByText(/allocation ID or configuration digest changed/)).toBeVisible()
    expect(panel().queryByText(/Allocation verified at/)).toBeNull()
  }
  data.respond = failed
  await user.click(button('Recheck allocation'))
  expect(await panel().findByText('Unable to confirm the request.')).toBeVisible()
  expect(writes()).toHaveLength(4)
  expect(readCounts()).toEqual([1, 1, 1])
  for (const [url, init] of writes()) {
    expect(url).toBe(verifyPath)
    expect(init?.method).toBe('POST')
    expect(init?.body).toBeUndefined()
    expect(new Headers(init?.headers).get('X-CSRF-Token')).toBe('csrf')
  }
})

it('downloads the complete credential-free allocation record locally, including the Manager digest', async () => {
  const { user, open, commit, allocation, writes } = setup()
  commit()
  await open()
  const click = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => {})
  const makeURL = vi.fn((_blob: Blob) => 'blob:allocation')
  vi.stubGlobal('URL', class extends URL { static createObjectURL = makeURL; static revokeObjectURL = vi.fn() })
  try {
    await user.click(await screen.findByRole('button', { name: 'Download configuration' }))
    expect(click).toHaveBeenCalledTimes(1)
    const file = makeURL.mock.calls[0][0]
    expect(file.type).toBe('application/json')
    const contents = await new Promise<string>((resolve, reject) => {
      const reader = new FileReader()
      reader.onload = () => resolve(String(reader.result))
      reader.onerror = reject
      reader.readAsText(file)
    })
    expect(JSON.parse(contents)).toEqual(allocation)
    expect(contents).not.toMatch(/csrf|password|private.key/i)
    expect(writes()).toHaveLength(0)
  } finally {
    click.mockRestore()
  }
})

it('never presents a migration, orphan or incomplete attempt as eligible for allocation', async () => {
  const { item, files, data, open, writes } = setup()
  const now = Date.now()
  expect(canAllocate(files, item, now)).toBe(true)
  expect(canAllocate(files, item, Date.parse(item.expiresAt))).toBe(false)
  expect(canAllocate({ ...files, expiresAt: new Date(0).toISOString() }, item, now)).toBe(false)
  expect(canAllocate({ ...files, expiresAt: new Date(now + 60_000).toISOString() }, item, now)).toBe(false)
  expect(canAllocate({ ...files, reservationId: 'other' }, item, now)).toBe(false)
  expect(canAllocate(stage('discarding'), item, now)).toBe(false)
  expect(canAllocate(stage('staging'), item, now)).toBe(false)
  expect(canAllocate({ ...files, members: files.members.slice(0, 2) }, item, now)).toBe(false)
  expect(canAllocate(files, reservation(true), now)).toBe(false)
  data.reservations = [reservation(true)]
  await open()
  await screen.findByText('Staged')
  expect(screen.queryByRole('button', { name: 'Allocate resources' })).toBeNull()
  expect(button('Clean up')).toBeEnabled()
  expect(writes()).toHaveLength(0)
})

it('hides a consumed lease even when the reservation list still shows it', async () => {
  const { item, data, open, commit, writes } = setup()
  commit()
  data.reservations = [item]
  await open()
  await screen.findByText('Allocated')
  expect(screen.getByText('No active reservations.')).toBeVisible()
  expect(screen.queryByRole('button', { name: /api.example.com/ })).toBeNull()
  expect(writes()).toHaveLength(0)
})
