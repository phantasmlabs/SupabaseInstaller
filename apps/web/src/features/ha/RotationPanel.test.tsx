import { screen } from '@testing-library/react'
import { json, setupDCS } from './haTestFixtures'

it('prepares, checks and discards only the paired candidate', async () => {
  const { data, open, user, writes } = setupDCS()
  const current = data.trust[0]
  const next = { ...current, id: '9'.repeat(32), expiresAt: new Date(Date.now() + 7200000).toISOString() }
  const path = '/api/ha/trust-rotations'
  const row = { currentId: current.id, next, digests: ['1', '2', '3'].map(n => n.repeat(64)) }
  data.respond = url => {
    if (url === path) return json({ rotations: [] })
    if (url === path + '/' + current.id + '/' + next.id) return new Response(null, { status: 204 })
    return json(row)
  }
  await open()
  const click = async (name: string) => user.click(await screen.findByRole('button', { name }))
  await click('Check rotation candidate')
  await click('Prepare dual trust')
  await screen.findByText(/3\/3 overlap receipts/)
  await click('Verify dual trust')
  await click('Discard candidate')
  await click('Confirm candidate removal')
  await screen.findByText(/Candidate removed/)
  const base = path + '/' + current.id
  expect(writes().map(([url]) => url)).toEqual([base, base + '/verify', base + '/' + next.id])
})

it('only applies a matching PostgreSQL preview and clears it after a lost reply', async () => {
  const { data, open, user, writes } = setupDCS()
  const current = data.trust[0]
  const next = { ...current, id: '9'.repeat(32), expiresAt: new Date(Date.now() + 7200000).toISOString() }
  const root = '/api/ha/trust-rotations'
  const base = root + '/' + current.id + '/' + next.id + '/postgres/3'
  const digests = ['1', '2', '3'].map(n => n.repeat(64))
  const digest = 'f'.repeat(64)
  let valid = false
  data.respond = url => {
    if (url === root) return json({ rotations: [{ currentId: current.id, next, digests }] })
    if (url === base + '/preview') return json({ currentId: current.id, nextId: next.id, goal: 3,
      verified: 1, pending: 1, seatSha256: valid ? ['', digests[1], digests[2]] : digests, digest })
    return json({}, 503)
  }
  await open()
  const click = async (name: string) => user.click(await screen.findByRole('button', { name }))
  await click('Check rotation candidate')
  await click('Preview Dual roots')
  await screen.findByText(/Cannot preview this phase/)
  const apply = 'Apply reviewed PostgreSQL phase'
  expect(screen.queryByRole('button', { name: apply })).toBeNull()
  valid = true
  await click('Preview Dual roots')
  await screen.findByText(/Confirmed steps 1\/9/)
  await click(apply)
  await screen.findByText(/Reload not confirmed/)
  expect(screen.queryByRole('button', { name: apply })).toBeNull()
  expect(writes().map(([url]) => url)).toEqual([base + '/preview', base + '/preview', base + '/apply/' + digest])
})

it('pins a stopped handoff to the maintenance hold, run and both verified generations', async () => {
  const { data, open, run, server, user, writes } = setupDCS()
  const current = data.trust[0]
  const next = { ...current, id: '9'.repeat(32), expiresAt: new Date(Date.now() + 7200000).toISOString() }
  const hold = 'a'.repeat(32)
  data.maintenance = { [server.id]: hold }
  data.maintenanceRuns = { [server.id]: run.id }
  data.shutdowns = {}
  data.runtimeCleanups = {}
  const target = '/api/ha/servers/' + server.id + '/maintenance/' + hold + '/runtime/' + run.id + '/trust/' + current.id + '/' + next.id
  data.respond = url => {
    if (url === '/api/ha/trust-rotations') return json({ rotations: [{ currentId: current.id, next, digests: ['1', '2', '3'].map(n => n.repeat(64)) }] })
    if (url === target) return new Response(null, { status: 204 })
    throw new Error('Unexpected request')
  }
  await open()
  const click = async (name: string) => user.click(await screen.findByRole('button', { name }))
  await click('Check rotation candidate')
  await click('Replace certificates while stopped')
  expect(writes()).toHaveLength(0)
  await click('Confirm certificate replacement')
  await screen.findByText(/Replacement certificates verified/)
  expect(writes().map(([url]) => url)).toEqual([target])
})

it('binds joint previews to dedicated hosts and requires a separate final confirmation', async () => {
  const { data, open, user, writes } = setupDCS()
  const current = data.trust[0]
  const next = { ...current, id: '9'.repeat(32), expiresAt: new Date(Date.now() + 7200000).toISOString() }
  const root = '/api/ha/trust-rotations'
  const base = root + '/' + current.id + '/' + next.id + '/joint'
  const digests = ['1', '2', '3'].map(n => n.repeat(64))
  const digest = 'f'.repeat(64)
  let joint = false
  data.respond = url => {
    if (url === root) return json({ rotations: [{ currentId: current.id, next, digests }] })
    if (url === base + '/9/preview') return json({ joint, currentId: current.id, nextId: next.id, goal: 9, verified: 6, pending: 0, seatSha256: digests, digest })
    if (url === base + '/9/apply/' + digest || url === base + '/complete') return new Response(null, { status: 204 })
    throw new Error('Unexpected request')
  }
  await open()
  const click = async (name: string) => user.click(await screen.findByRole('button', { name }))
  await click('Check rotation candidate')
  await user.click(await screen.findByLabelText('Joint rotation on dedicated hosts'))
  await click('Preview New roots only')
  await screen.findByText(/Cannot preview this phase/)
  joint = true
  await click('Preview New roots only')
  await click('Apply reviewed joint phase')
  await click('Finish joint rotation')
  expect(writes().map(([url]) => url)).not.toContain(base + '/complete')
  await click('Confirm certificate replacement')
  await screen.findByText(/Joint replacement verified/)
  expect(writes().map(([url]) => url)).toEqual([base + '/9/preview', base + '/9/preview', base + '/9/apply/' + digest, base + '/complete'])
})
