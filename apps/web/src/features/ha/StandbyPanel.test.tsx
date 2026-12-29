import { screen, waitFor, within } from '@testing-library/react'
import { json, reservationId, serversPath, setupPrimary } from './haTestFixtures'
import type { HAStandby } from './types'

const button = (name: string) => screen.getByRole('button', { name })
const seatB = () => within(screen.getByRole('region', { name: 'Standby B' }))
const start = serversPath + '/' + reservationId + '/standbys/'
const stop = (s: HAStandby) => '/api/ha/standbys/' + s.id

function setup(remaining?: number) {
  const fixture = setupPrimary(remaining)
  const { primary, data, run } = fixture
  data.primaries = [primary]
  const b: HAStandby = { ...primary, id: '4'.repeat(32), primaryId: primary.id, seat: 'B', nodeId: run.members[1].nodeId }
  const c: HAStandby = { ...b, id: '5'.repeat(32), seat: 'C', nodeId: run.members[2].nodeId }
  return { ...fixture, b, c }
}

it('clones each seat separately, verifies streaming and keeps the primary pinned until both stop', async () => {
  const { user, open, data, b, c, writes } = setup()
  data.respond = url => {
    for (const s of [b, c]) {
      if (url === start + s.seat) {
        data.standbys = [...data.standbys, s]
        return json({ ...s, rootKey: 'never-display' }, 201)
      }
      if (url === stop(s) + '/verify') return json(s)
      if (url === stop(s)) {
        data.standbys = data.standbys.filter(row => row.id !== s.id)
        return new Response(null, { status: 204 })
      }
    }
    throw new Error('unexpected request')
  }
  await open()
  await user.click(await screen.findByRole('button', { name: 'Start standby B' }))
  const dialog = screen.getByRole('alertdialog')
  expect(dialog).toHaveTextContent('copies the database from node-a to dedicated persistent volumes on node-b')
  expect(dialog).toHaveTextContent('Automatic promotion stays disabled.')
  await user.click(button('Cancel'))
  expect(writes()).toHaveLength(0)
  for (const s of [b, c]) {
    await user.click(button('Start standby ' + s.seat))
    await user.click(button('Confirm standby ' + s.seat + ' startup'))
    await waitFor(() => expect(button('Recheck standby ' + s.seat)).toBeEnabled())
    expect(button('Stop Patroni')).toBeDisabled()
    expect(screen.queryByText('never-display')).toBeNull()
  }
  await user.click(button('Recheck standby B'))
  await seatB().findByText(/Streaming verified at/)
  for (const s of [b, c]) {
    expect(button('Stop Patroni')).toBeDisabled()
    await user.click(button('Stop standby ' + s.seat))
    expect(screen.getByRole('alertdialog')).toHaveTextContent('can block writes')
    await user.click(button('Confirm standby ' + s.seat + ' shutdown'))
    await screen.findByText('Standby ' + s.seat + ' stopped. The volumes were preserved.')
    await waitFor(() => expect(button('Start standby ' + s.seat)).toBeEnabled())
  }
  expect(button('Stop Patroni')).toBeEnabled()
  expect(writes().map(([url, init]) => [url, init?.method, init?.body])).toEqual([
    [start + 'B', 'POST', undefined], [start + 'C', 'POST', undefined], [stop(b) + '/verify', 'POST', undefined],
    [stop(b), 'DELETE', undefined], [stop(c), 'DELETE', undefined],
  ])
  for (const [, init] of writes()) expect(new Headers(init?.headers).get('X-CSRF-Token')).toBe('csrf')
})

it('prevents conflicting actions during a clone and after a lost reply, then rejects a wrong-seat verification', async () => {
  const { user, open, data, b, c, writes } = setup()
  let finish!: () => void
  const pending = new Promise<void>(resolve => { finish = resolve })
  data.respond = () => {
    data.standbys = [b]
    return pending.then(() => json({ error: { code: 'HA_STANDBY_FAILED', message: 'private-agent-error' } }, 502))
  }
  await open()
  await user.click(await screen.findByRole('button', { name: 'Start standby B' }))
  await user.click(button('Confirm standby B startup'))
  expect(button('Stop Patroni')).toBeDisabled()
  expect(button('Start standby C')).toBeDisabled()
  finish()
  await screen.findByText('Standby startup could not be confirmed')
  expect(screen.queryByText('private-agent-error')).toBeNull()
  expect(button('Stop Patroni')).toBeDisabled()
  data.respond = () => json(c)
  await user.click(button('Recheck standby B'))
  await seatB().findByText('Standby check failed')
  expect(screen.queryByText(/Streaming verified at/)).toBeNull()
  expect(writes().map(([url]) => url)).toEqual([start + 'B', stop(b) + '/verify'])
})

it('rejects duplicate or mismatched records and keeps the shutdown guard on refresh errors', async () => {
  const { user, open, data, b, c, writes } = setup()
  data.standbys = [b, { ...b, id: c.id }]
  await open()
  await screen.findByText('Cannot confirm standby status')
  for (const change of [{ primaryId: c.id }, { nodeId: c.nodeId }, { systemId: '1' }, { seedId: c.id }, { dcsId: c.id }]) {
    data.standbys = [{ ...b, ...change }]
    await user.click(button('Refresh standbys'))
    await waitFor(() => expect(button('Refresh standbys')).toBeEnabled())
    expect(screen.getByText('Cannot confirm standby status')).toBeInTheDocument()
    expect(button('Stop Patroni')).toBeDisabled()
    expect(screen.queryByRole('button', { name: 'Stop standby B' })).toBeNull()
  }
  data.standbyStatus = 404
  data.standbys = []
  await user.click(button('Refresh standbys'))
  await waitFor(() => expect(button('Refresh standbys')).toBeEnabled())
  expect(button('Stop Patroni')).toBeDisabled()
  expect(writes()).toHaveLength(0)
})

it('allows shutdown retry after certificate expiry while rejecting startup and verification', async () => {
  const { user, open, data, b, writes } = setup(-1)
  data.standbys = [b]
  data.respond = () => {
    data.standbys = [{ ...b, state: 'stopping' }]
    return json({ error: { code: 'HA_STANDBY_CLEANUP_PENDING', message: 'sensitive' } }, 503)
  }
  await open()
  await screen.findByRole('button', { name: 'Stop standby B' })
  expect(button('Start standby C')).toBeDisabled()
  expect(button('Recheck standby B')).toBeDisabled()
  await user.click(button('Stop standby B'))
  await user.click(button('Confirm standby B shutdown'))
  await screen.findByText('Standby shutdown could not be confirmed')
  expect(button('Stop Patroni')).toBeDisabled()
  data.respond = () => {
    data.standbys = [{ ...b, state: 'stopped' }]
    return new Response(null, { status: 204 })
  }
  await user.click(button('Retry standby B shutdown'))
  await user.click(button('Confirm standby B shutdown'))
  await screen.findByText('Standby B stopped. The volumes were preserved.')
  expect(button('Stop Patroni')).toBeEnabled()
  expect(writes().map(([url]) => url)).toEqual([stop(b), stop(b)])
})

it('preserves primary controls for Managers with no standby API', async () => {
  const { data, open } = setup()
  data.standbyStatus = 404
  await open()
  await screen.findByText('This Manager does not support standby startup.')
  expect(button('Stop Patroni')).toBeEnabled()
})

it('clears streaming confirmation if replay can no longer be verified', async () => {
  const { user, open, data, b } = setup()
  data.standbys = [b]
  data.respond = () => json(b)
  await open()
  await user.click(await screen.findByRole('button', { name: 'Recheck standby B' }))
  await seatB().findByText(/Streaming verified at/)
  data.respond = () => json({ error: { code: 'HA_STANDBY_CHANGED', message: 'private-agent-detail' } }, 409)
  await waitFor(() => expect(button('Recheck standby B')).toBeEnabled())
  await user.click(button('Recheck standby B'))
  await seatB().findByText(/whether WAL replay is paused/)
  expect(screen.queryByText(/Streaming verified at/)).toBeNull()
  expect(screen.queryByText(/private-agent-detail/)).toBeNull()
})
