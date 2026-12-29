import { screen, waitFor } from '@testing-library/react'
import { json, setupPrimary } from './haTestFixtures'
import type { HAStandby, HASwitch } from './types'

const button = (name: string) => screen.getByRole('button', { name })
const find = (name: string) => screen.findByRole('button', { name })

function setup(remaining?: number) {
  const fixture = setupPrimary(remaining)
  const { primary, data, run } = fixture
  data.primaries = [primary]
  const b: HAStandby = { ...primary, id: '4'.repeat(32), primaryId: primary.id, seat: 'B', nodeId: run.members[1].nodeId }
  data.standbys = [b, { ...b, id: '5'.repeat(32), seat: 'C', nodeId: run.members[2].nodeId }]
  const active: HASwitch = { ...primary, id: '6'.repeat(32), primaryId: primary.id, leader: 'B', target: 'B', state: 'active' }
  return { ...fixture, active, path: '/api/ha/primaries/' + primary.id + '/switch/' }
}

it('switches to B, rechecks live roles and returns to A before restoring shutdown controls', async () => {
  const { open, user, writes, data, active, path } = setup()
  data.respond = url => {
    if (url === path + 'B') data.switches = [active]
    if (url === path + 'A') {
      data.switches = []
      return json({ ...active, leader: 'A', target: 'A', state: 'closed' })
    }
    return json(active)
  }
  await open()
  await user.click(await find('Switch to C'))
  expect(screen.getByRole('alertdialog')).toHaveTextContent('Make node-c the database leader')
  await user.click(button('Cancel'))
  expect(writes()).toHaveLength(0)
  await user.click(button('Switch to B'))
  await user.click(button('Confirm switch'))
  await screen.findByText(/Recorded leader · Seat B/)
  expect(screen.queryByText('Primary running')).toBeNull()
  expect(screen.queryByRole('button', { name: /Stop Patroni|Stop standby|Recheck standby|Recheck Patroni|Switch to C/ })).toBeNull()
  await user.click(button('Recheck roles'))
  await screen.findByText('Leader and replicas verified.')
  await user.click(button('Return to A'))
  await user.click(button('Confirm switch'))
  await screen.findByText('Primary running')
  expect(button('Stop standby C')).toBeEnabled()
  expect(writes().map(([url, init]) => [url, init?.method, init?.body])).toEqual(
    ['B', 'verify', 'A'].map(seat => [path + seat, 'POST', undefined]))
})

it.each(['Retry switch to C', 'Cancel pending switch'])('recovers a pending switch via %s', async name => {
  const { open, user, writes, data, active, path } = setup()
  const cancel = name.startsWith('Cancel')
  data.switches = [{ ...active, leader: 'A', target: 'C', state: 'switching' }]
  data.respond = () => {
    const result: HASwitch = cancel ? { ...active, leader: 'A', target: 'A', state: 'closed' } :
      { ...active, leader: 'C', target: 'C' }
    data.switches = cancel ? [] : [result]
    return json(result)
  }
  await open()
  await user.click(await find(name))
  expect(screen.queryByText('Primary running')).toBeNull()
  if (cancel) expect(screen.getByRole('alertdialog')).toHaveTextContent('still holds write authority')
  await user.click(button(cancel ? 'Confirm cancellation' : 'Confirm switch'))
  await screen.findByText(cancel ? 'Primary running' : /Recorded leader · Seat C/)
  expect(writes().map(([url]) => url)).toEqual([path + (cancel ? 'A' : 'C')])
})

it('blocks mismatched switch records and incomplete replicas, then refreshes roles', async () => {
  const { open, user, data, active } = setup()
  data.switches = [{ ...active, systemId: '42' }]
  await open()
  await screen.findByText('Cannot confirm database roles')
  expect(screen.queryByText('Primary running')).toBeNull()
  data.switches = [active]
  data.standbys.pop()
  await user.click(button('Refresh roles'))
  await waitFor(() => expect(button('Return to A')).toBeDisabled())
  expect(button('Recheck roles')).toBeDisabled()
})

it('requires a fresh role lookup after a wrong-seat receipt, without echoing private details', async () => {
  const { open, user, data, active } = setup()
  data.respond = () => json({ ...active, rootKey: 'private-detail' })
  await open()
  await user.click(await find('Switch to C'))
  await user.click(button('Confirm switch'))
  await screen.findByText('Cannot confirm database roles')
  expect(screen.queryByText('Primary running')).toBeNull()
  expect(screen.queryByText(/private-detail/)).toBeNull()
  data.switches = [active]
  await user.click(button('Refresh roles'))
  await screen.findByText(/Recorded leader · Seat B/)
})

it('keeps standby management on older Managers without advertising switches', async () => {
  const { data, open } = setup()
  data.switchStatus = 404
  await open()
  expect(await find('Stop standby B')).toBeEnabled()
  expect(screen.queryByText('Planned switchover')).toBeNull()
})

it('blocks a fresh switch near certificate expiry while permitting return to A', async () => {
  const { open, user, data, active } = setup(300_000)
  await open()
  expect(await find('Switch to B')).toBeDisabled()
  expect(button('Switch to C')).toBeDisabled()
  data.switches = [active]
  await user.click(button('Refresh roles'))
  await waitFor(() => expect(button('Return to A')).toBeEnabled())
  expect(screen.getByText(/Return to A before the certificates expire/)).toBeInTheDocument()
})
