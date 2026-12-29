import { screen, waitFor } from '@testing-library/react'
import { setupPrimary } from './haTestFixtures'
import type { HAApp, HAStandby, HAWriter } from './types'

function lab() {
  const fixture = setupPrimary()
  const { data, run, primary, user } = fixture
  data.primaries = [primary]
  const b: HAStandby = { ...primary, id: '4'.repeat(32), primaryId: primary.id, seat: 'B', nodeId: run.members[1].nodeId }
  data.standbys = [b, { ...b, seat: 'C', nodeId: run.members[2].nodeId, id: '5'.repeat(32) }]
  const a: HAWriter = { ...b, id: '6'.repeat(32), seat: 'A', port: 5432, nodeId: run.members[0].nodeId }
  data.writers = [a, { ...a, seat: 'C', id: '7'.repeat(32), nodeId: run.members[2].nodeId }]
  const app: HAApp = { ...b, id: '8'.repeat(32), rest: 1, functions: 1 }
  data.apps = [app]
  data.gateways = [{ ...app, id: '9'.repeat(32), apps: [app], perSeat: true }]
  const stop = async () => {
    const button = await screen.findByRole('button', { name: 'Stop HA lab' })
    await waitFor(() => expect(button).toBeEnabled())
    await user.click(button)
    await user.click(screen.getByRole('button', { name: 'Traffic moved, stop lab' }))
  }
  return { ...fixture, stop }
}

it('resumes after a lost HTTP reply and stops only confirmed runtime IDs in dependency order', async () => {
  const { open, data, writes, stop, seed } = lab()
  const resources = ['gateways', 'apps', 'writers', 'standbys', 'primaries', 'dcs'] as const
  const expected = resources.flatMap(key => data[key].map(row => '/api/ha/' + key + '/' + row.id))
  data.respond = url => {
    for (const key of resources) {
      const index = data[key].findIndex(row => url === '/api/ha/' + key + '/' + row.id)
      if (index < 0) continue
      data[key].splice(index, 1)
      if (key === 'apps') throw new Error('lost reply')
      return new Response(null, { status: 204 })
    }
    throw new Error('unexpected request')
  }
  await open()
  await stop()
  await screen.findByText(/Paused at Stopping apps B/)
  expect(data.writers).toHaveLength(2)
  await stop()
  await screen.findByText(/Lab stopped\./, {}, { timeout: 4000 })
  expect(writes().map(([url, init]) => [url, init?.method])).toEqual(expected.map(url => [url, 'DELETE']))
  expect(data.seeds).toEqual([seed])
  expect(data.workspaces).toHaveLength(1)
  expect(data.trust).toHaveLength(1)
  expect(screen.getByRole('button', { name: 'Start or resume HA lab' })).toBeEnabled()
}, 10000)

it.each(['switch', 'unknown', 'stale', 'starting'])('prevents partial shutdown on %s state', async scenario => {
  const { open, data, primary, stop, writes } = lab()
  if (scenario === 'switch') data.switches = [{ ...primary, primaryId: primary.id, id: 'd'.repeat(32), state: 'active', leader: 'B', target: 'B' }]
  if (scenario === 'unknown') data.writerStatus = 503
  if (scenario === 'stale') data.writers[0].systemId = '123'
  if (scenario === 'starting') data.standbys[0].state = 'starting'
  await open()
  await stop()
  await screen.findByText(/Paused at Shutdown inventory/)
  expect(writes()).toHaveLength(0)
})

it('holds startup across panel reopen and releases only the observed maintenance token', async () => {
  const { open, data, user, server, run, writes } = lab()
  const token = 'e'.repeat(32)
  const base = '/api/ha/servers/' + server.id + '/maintenance/'
  data.respond = url => {
    if (url === base + run.id) data.maintenance[server.id] = token
    else if (url === base + token) delete data.maintenance[server.id]
    else throw new Error('unexpected request')
    return new Response(null, { status: 204 })
  }
  const click = async (name: string) => {
    const button = await screen.findByRole('button', { name })
    await waitFor(() => expect(button).toBeEnabled())
    await user.click(button)
  }
  await open()
  await click('Enter maintenance')
  await click('Block startup')
  await screen.findByText(/Maintenance active/)
  await click('Hide reservations')
  await open()
  await screen.findByText(/Maintenance active/)
  expect(screen.getByRole('button', { name: 'Start or resume HA lab' })).toBeDisabled()
  await click('End maintenance')
  await click('Allow startup')
  await waitFor(() => expect(screen.getByRole('button', { name: 'Start or resume HA lab' })).toBeEnabled())
  expect(writes().map(([url, init]) => [url, init?.method])).toEqual([[base + run.id, 'POST'], [base + token, 'DELETE']])
})

it('hands a maintenance shutdown to Manager once and blocks release while it is resuming', async () => {
  const { data, open, server, run, stop, writes } = lab()
  const token = 'c'.repeat(32)
  data.maintenance[server.id] = token
  data.shutdowns = {}
  const route = '/api/ha/servers/' + server.id + '/maintenance/' + token + '/shutdown/' + run.id
  data.respond = url => {
    if (url !== route) throw new Error('unexpected request')
    data.shutdowns = { [server.id]: run.id }
    return new Response(null, { status: 503 })
  }
  await open()
  await stop()
  await screen.findByText(/Manager is stopping the HA lab/)
  expect(screen.getByRole('button', { name: 'End maintenance' })).toBeDisabled()
  expect(screen.getByRole('button', { name: 'Stop HA lab' })).toBeDisabled()
  expect(writes().map(([url, init]) => [url, init?.method])).toEqual([[route, 'POST']])
})

it.each([true, false])('pins explicit runtime cleanup to the held run with active database %s', async running => {
  const { data, open, server, run, user, writes } = lab()
  if (!running) data.dcs = []
  const key = 'a'.repeat(32)
  data.maintenance[server.id] = key
  data.maintenanceRuns = { [server.id]: run.id }
  data.shutdowns = {}
  data.runtimeCleanups = {}
  const route = '/api/ha/servers/' + server.id + '/maintenance/' + key + '/runtime/' + run.id
  data.respond = url => {
    if (url !== route) throw new Error('unexpected request')
    data.runtimeCleanups = { [server.id]: run.id }
    return new Response(null, { status: 503 })
  }
  await open()
  const button = await screen.findByRole('button', { name: 'Remove HA runtime' })
  await waitFor(() => expect(button).toBeEnabled())
  await user.click(button)
  expect(writes()).toHaveLength(0)
  await user.click(screen.getByRole('button', { name: 'Traffic moved, remove runtime' }))
  await screen.findByText(/Manager is removing the runtime/)
  expect(screen.getByRole('button', { name: 'End maintenance' })).toBeDisabled()
  expect(writes().map(([url, init]) => [url, init?.method])).toEqual([[route, 'DELETE']])
})

it('requires an exact server confirmation and locks maintenance during permanent deletion', async () => {
  const { data, open, server, run, user, writes } = lab()
  const key = 'a'.repeat(32)
  data.dcs = []
  data.trust = []
  data.maintenance[server.id] = key
  data.maintenanceRuns = { [server.id]: run.id }
  data.runtimeCleanups = {}
  data.dataPurges = {}
  data.shutdowns = {}
  const route = '/api/ha/servers/' + server.id + '/maintenance/' + key + '/data/' + run.id
  data.respond = url => {
    if (url !== route) throw new Error('unexpected request')
    data.dataPurges = { [server.id]: run.id }
    return new Response(null, { status: 503 })
  }
  await open()
  const button = await screen.findByRole('button', { name: 'Delete HA data' })
  await waitFor(() => expect(button).toBeEnabled())
  await user.click(button)
  const confirm = screen.getByRole('button', { name: 'Permanently delete data' })
  const input = screen.getByLabelText('Type DELETE ' + server.id)
  await user.type(input, 'DELETE ')
  expect(confirm).toBeDisabled()
  expect(writes()).toHaveLength(0)
  await user.type(input, server.id)
  await user.click(confirm)
  await screen.findByText(/Manager is deleting data/)
  expect(screen.getByRole('button', { name: 'End maintenance' })).toBeDisabled()
  expect(writes().map(([url, init]) => [url, init?.method, init?.body])).toEqual([[route, 'DELETE', JSON.stringify({ confirm: 'DELETE ' + server.id })]])
})
