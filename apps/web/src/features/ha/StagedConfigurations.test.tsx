import { screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import {
  allocationsPath, serversPath, inventory, json, mount, path, reservation, reservationId, reservationsPath,
  stage, stageId, stagesPath, verification, verifyPath,
} from './haTestFixtures'

const stagePath = reservationsPath + '/' + reservationId + '/stage'
const cleanupPath = stagesPath + '/' + stageId
const stageButton = () => screen.getByRole('button', { name: 'Stage configuration' })
const releaseButton = () => screen.getByRole('button', { name: 'Release' })
const panel = () => within(screen.getByRole('region', { name: 'Staged configurations' }))

const stageError = (code: string, message: string, status: number) => json({ error: { code, message } }, status)

function setup(handle: typeof fetch) {
  const item = reservation()
  const fetcher = vi.fn(async (url: RequestInfo | URL, init?: RequestInit) => {
    if (url === path) return json(inventory)
    if (url === allocationsPath) return json({ allocations: [] })
    if (url === serversPath) return json({ servers: [] })
    if (url === reservationsPath) return json({ reservations: [item] })
    if (url === verifyPath) return json(verification(item))
    return handle(url, init)
  })
  mount(fetcher, true)
  const user = userEvent.setup()
  async function open() {
    await user.click(screen.getByRole('button', { name: 'View reservations' }))
    await user.click(await screen.findByRole('button', { name: /api.example.com/ }))
  }
  async function verify() {
    await user.click(screen.getByRole('button', { name: 'Verify again' }))
    await screen.findByText('Reservation verified')
  }
  return { user, fetcher, open, verify }
}

it('requires both verification and an explicit, authenticated request, then blocks release until cleanup', async () => {
  let attempt = 0
  const { user, fetcher, open, verify } = setup(async url => {
    if (url === stagesPath) return json({ stages: [] })
    if (url === stagePath) return json({ ...stage(), id: ++attempt === 1 ? stageId : 'c'.repeat(32) }, 201)
    if (url === cleanupPath) return new Response(null, { status: 204 })
    throw new Error('unexpected request')
  })
  await screen.findByText('One primary, two standbys')
  expect(fetcher.mock.calls.map(([url]) => url)).toEqual([path])
  await open()
  expect(screen.queryByRole('button', { name: 'Stage configuration' })).toBeNull()
  await verify()
  expect(screen.getByText(/isolated directories on all three Agents/)).toBeVisible()
  expect(fetcher.mock.calls.filter(([, init]) => init?.method).map(([url]) => url)).toEqual([verifyPath])
  await user.click(stageButton())
  expect(await panel().findByText('Staged')).toBeVisible()
  expect(panel().getByText('Seat B · node-b')).toBeVisible()
  expect(panel().getByText('b'.repeat(64))).toBeVisible()
  expect(releaseButton()).toBeDisabled()
  await user.click(releaseButton())
  expect(screen.queryByRole('button', { name: 'Stage configuration' })).toBeNull()
  await user.click(panel().getByRole('button', { name: 'Clean up' }))
  await panel().findByText('Configuration removed from all three Agents.')
  expect(releaseButton()).toBeEnabled()
  await user.click(stageButton())
  expect(await panel().findByText('Staged')).toBeVisible()
  expect(panel().queryByText(/Configuration removed/)).toBeNull()
  const writes = fetcher.mock.calls.filter(([url, init]) => url !== verifyPath && init?.method)
  expect(writes.map(([url, init]) => [url, init?.method])).toEqual([
    [stagePath, 'POST'], [cleanupPath, 'DELETE'], [stagePath, 'POST'],
  ])
  for (const [, init] of writes) {
    expect(init?.body).toBeUndefined()
    expect(new Headers(init?.headers).get('X-CSRF-Token')).toBe('csrf')
  }
})

it('rechecks the three stored digests without writing or retaining a stale success', async () => {
  const original = stage()
  let checks = 0
  const { user, open, fetcher } = setup(async url => {
    if (url === stagesPath) return json({ stages: [original] })
    if (url === cleanupPath + '/verify') {
      checks++
      if (checks === 1) return json(original)
      if (checks === 2) return json({ ...original, members: original.members.map(m => ({ ...m, sha256: 'd'.repeat(64) })) })
      return stageError('HA_STAGE_CHANGED', 'File mismatch on an Agent.', 409)
    }
    throw new Error('unexpected request')
  })
  await open()
  const button = () => panel().getByRole('button', { name: 'Recheck files' })
  await user.click(button())
  expect(await panel().findByText(/All three files matched at/)).toBeVisible()
  await user.click(button())
  expect(await panel().findByText(/could not be confirmed for this staging attempt/)).toBeVisible()
  expect(panel().queryByText(/All three files matched at/)).toBeNull()
  await waitFor(() => expect(button()).toBeEnabled())
  await user.click(button())
  expect(await panel().findByText('File mismatch on an Agent.')).toBeVisible()
  expect(releaseButton()).toBeDisabled()
  await waitFor(() => expect(panel().getByRole('button', { name: 'Clean up' })).toBeEnabled())
  const requests = fetcher.mock.calls.filter(([, init]) => init?.method)
  expect(requests).toHaveLength(3)
  for (const [url, init] of requests) {
    expect(url).toBe(cleanupPath + '/verify')
    expect(init?.method).toBe('POST')
    expect(init?.body).toBeUndefined()
    expect(new Headers(init?.headers).get('X-CSRF-Token')).toBe('csrf')
  }
})

it('retains expired cleanup attempts when reservations cannot load, including partial cleanup and retry', async () => {
  const user = userEvent.setup()
  const orphan = stage('discarding')
  orphan.expiresAt = new Date(0).toISOString()
  orphan.members[0].state = 'discarded'
  let attempts = 0
  mount(async url => {
    if (url === path) return json(inventory)
    if (url === allocationsPath) return json({ allocations: [] })
    if (url === serversPath) return json({ servers: [] })
    if (url === reservationsPath) return stageError('UNAVAILABLE', 'No reservations available.', 503)
    if (url === stagesPath) return json({ stages: [orphan, { ...stage('discarded'), id: 'c'.repeat(32) }] })
    if (url === cleanupPath) return ++attempts === 1
      ? stageError('HA_STAGE_CLEANUP_PENDING', 'An Agent is offline.', 503)
      : new Response(null, { status: 204 })
    throw new Error('unexpected request')
  }, true)
  await user.click(screen.getByRole('button', { name: 'View reservations' }))
  expect(await screen.findByText('Reservations unavailable')).toBeVisible()
  expect(await panel().findByText('Reservation expired')).toBeVisible()
  expect(panel().queryByRole('button', { name: 'Recheck files' })).toBeNull()
  expect(panel().getByText('Cleanup pending')).toBeVisible()
  expect(panel().getByText('Removed')).toBeVisible()
  await user.click(panel().getByRole('button', { name: 'Retry cleanup' }))
  expect(await panel().findByText('An Agent is offline.')).toBeVisible()
  expect(attempts).toBe(1)
  await user.click(panel().getByRole('button', { name: 'Retry cleanup' }))
  await panel().findByText('Configuration removed from all three Agents.')
  expect(attempts).toBe(2)
  expect(panel().queryByText('Reservation expired')).toBeNull()
})

it.each([
  ['HA_STAGE_FAILED', 502, 'Staging failed and all files were removed.'],
  ['HA_STAGE_UNSUPPORTED', 409, 'Update this Agent before staging.'],
] as const)('refreshes after %s without retrying the write', async (code, status, message) => {
  const { user, fetcher, open, verify } = setup(async url => {
    if (url === stagesPath) return json({ stages: [] })
    if (url === stagePath) return stageError(code, message, status)
    throw new Error('unexpected request')
  })
  await open()
  await verify()
  await user.click(stageButton())
  expect(await panel().findByText(message)).toBeVisible()
  expect(fetcher.mock.calls.filter(([url]) => url === stagesPath)).toHaveLength(2)
  expect(fetcher.mock.calls.filter(([url]) => url === stagePath)).toHaveLength(1)
  expect(releaseButton()).toBeEnabled()
  expect(stageButton()).toBeEnabled()
})

it('reconciles an incomplete rollback and keeps release disabled until all Agents remove their files', async () => {
  let pending = false
  const { user, open, verify } = setup(async url => {
    if (url === stagesPath) return json({ stages: pending ? [stage('discarding')] : [] })
    if (url === stagePath) {
      pending = true
      return stageError('HA_STAGE_CLEANUP_PENDING', 'Cleanup is incomplete.', 503)
    }
    if (url === cleanupPath) return new Response(null, { status: 204 })
    throw new Error('unexpected request')
  })
  await open()
  await verify()
  await user.click(stageButton())
  await panel().findByText('Cleanup is incomplete.')
  expect(panel().getByText('Cleanup pending')).toBeVisible()
  expect(releaseButton()).toBeDisabled()
  await user.click(panel().getByRole('button', { name: 'Retry cleanup' }))
  await panel().findByText('Configuration removed from all three Agents.')
  expect(panel().queryByText('Cleanup is incomplete.')).toBeNull()
  expect(releaseButton()).toBeEnabled()
})

it('does not write while stage status is unavailable or the Manager is still staging files', async () => {
  let available = false
  const { user, fetcher, open, verify } = setup(async url => {
    if (url === stagesPath) return available ? json({ stages: [stage('staging')] }) : stageError('UNAVAILABLE', 'Cannot check stages.', 503)
    throw new Error('unexpected write')
  })
  await open()
  await verify()
  expect(panel().getByText('Staging status unavailable')).toBeVisible()
  expect(stageButton()).toBeDisabled()
  expect(releaseButton()).toBeDisabled()
  available = true
  await user.click(panel().getByRole('button', { name: 'Refresh stages' }))
  await waitFor(() => expect(panel().getByText('Staging')).toBeVisible())
  expect(releaseButton()).toBeDisabled()
  expect(panel().getByRole('button', { name: 'Clean up' })).toBeDisabled()
  expect(fetcher.mock.calls.filter(([, init]) => init?.method).map(([url]) => url)).toEqual([verifyPath])
})
