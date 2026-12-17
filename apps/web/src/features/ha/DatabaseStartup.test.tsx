import { screen, waitFor } from '@testing-library/react'
import { json, serversPath, setupPrimary } from './haTestFixtures'
import type { HAStandby, HAWriter } from './types'

const button = (name: string) => screen.getByRole('button', { name })
const label = 'Start or resume HA database'

it.each(['database', 'gateway', 'partial apps', 'missing service'])('resumes startup without duplicate writes after a lost response (%s)', async scenario => {
  const { data, server, primary, run, seed, user, open, writes } = setupPrimary(undefined, ['auth', 'storage', 'supavisor'])
  const base = serversPath + '/' + server.id
  const [workspace] = data.workspaces
  const [trust] = data.trust
  seed.dcsId = run.id
  data.workspaces = []
  data.trust = []
  data.dcs = []
  data.seeds = []
  const b: HAStandby = { ...primary, id: '4'.repeat(32), primaryId: primary.id, seat: 'B', nodeId: run.members[1].nodeId }
  const c: HAStandby = { ...b, id: '5'.repeat(32), seat: 'C', nodeId: run.members[2].nodeId }
  const writer: HAWriter = { ...b, id: '6'.repeat(32), seat: 'A', nodeId: run.members[0].nodeId, port: 5432 }
  const other: HAWriter = { ...writer, id: '7'.repeat(32), seat: 'C', nodeId: run.members[2].nodeId }
  const apps = server.members.map(({ seat, nodeId }, i) => ({
    ...b, seat, nodeId, auth: 1, storage: 1, storageBackendSHA256: '9'.repeat(64),
    supavisor: scenario === 'missing service' && i === 1 ? 0 : 1, id: String(81 + i).repeat(16), rest: 1, functions: 1, requireJwt: true,
  }))
  const routes = apps.map((app, i) => ({ ...app, id: String(91 + i).repeat(16), apps, perSeat: true }))
  data.respond = url => {
    for (const row of routes) {
      if (url === base + '/gateways/' + row.seat) {
        data.gateways.push(row)
        if (row.seat === 'B') throw new Error('lost gateway response')
        return json(row)
      }
      if (url === '/api/ha/gateways/' + row.id + '/verify') return json(row)
    }
    switch (url) {
      case base + '/app-batches/ABC':
        data.apps = scenario === 'partial apps' ? apps.slice(0, 2) : apps
        return json({ apps })
      case '/api/ha/standbys/' + c.id + '/verify': return json(c)
      case '/api/ha/writers/' + writer.id + '/verify': return json(writer)
      case '/api/ha/writers/' + other.id + '/verify': return json(other)
      case base + '/writers/A': data.writers.push(writer); return json(writer)
      case base + '/writers/C': data.writers.push(other); return json(other)
      case base + '/verify': return json(server)
      case base + '/workspace': data.workspaces.push(workspace); return json(workspace)
      case base + '/trust': data.trust.push(trust); return json(trust)
      case base + '/dcs': data.dcs.push(run); return json(run)
      case base + '/seed': data.seeds.push(seed); return json(seed)
      case base + '/primary': data.primaries.push(primary); return json(primary)
      case base + '/standbys/B': data.standbys.push(b); throw new Error('lost reply')
      case base + '/standbys/C': data.standbys.push(c); return json(c)
      case '/api/ha/workspaces/' + workspace.id + '/verify': return json(workspace)
      case '/api/ha/trust/' + trust.id + '/verify': return json(trust)
      case '/api/ha/dcs/' + run.id + '/verify': return json(run)
      case '/api/ha/primaries/' + primary.id + '/verify': return json(primary)
      case '/api/ha/standbys/' + b.id + '/verify': return json(b)
      default: throw new Error('unexpected request')
    }
  }
  await open()
  async function start() {
    const label = scenario === 'database' ? 'Start or resume HA database' : 'Start or resume HA lab'
    await waitFor(() => expect(button(label)).toBeEnabled())
    await user.click(button(label))
    if (scenario !== 'database') expect(screen.getByRole('alertdialog')).toHaveTextContent('Auth, Storage, Supavisor')
    await user.click(button(scenario === 'database' ? 'Confirm database startup' : 'Confirm lab startup'))
  }
  await start()
  await screen.findByText(/Paused at Standby B/, {}, { timeout: 4000 })
  expect(data.standbys).toEqual([b])
  await start()
  const extra: string[] = []
  if (scenario === 'database') {
    await screen.findByText(/Database startup completed/, {}, { timeout: 4000 })
  } else if (scenario === 'partial apps' || scenario === 'missing service') {
    await screen.findByText(/Paused at Application readiness/)
    expect(data.gateways).toHaveLength(0)
    extra.push('app-batches/ABC')
  } else {
    await screen.findByText(/Paused at Private HTTP gateway B/)
    expect(data.gateways).toHaveLength(2)
    await start()
    await screen.findByText(/Lab startup completed/)
    expect(data.gateways).toHaveLength(3)
    extra.push('app-batches/ABC', 'gateways/A', 'gateways/B', 'gateways/C')
  }
  expect(data.standbys).toEqual([b, c])
  expect(writes().map(([url]) => url).filter(url => !String(url).endsWith('/verify')))
    .toEqual(['workspace', 'trust', 'dcs', 'seed', 'primary', 'standbys/B', 'standbys/C', 'writers/A', 'writers/C', ...extra].map(p => base + '/' + p))
}, 15000)

it('does not create files when the workspace inventory is unavailable', async () => {
  const { data, user, open, server, writes } = setupPrimary()
  data.workspaceStatus = 503
  data.respond = url => {
    if (url === serversPath + '/' + server.id + '/verify') return json(server)
    throw new Error('unexpected request')
  }
  await open()
  await user.click(await screen.findByRole('button', { name: label }))
  await user.click(button('Cancel'))
  expect(writes()).toHaveLength(0)
  await user.click(button(label))
  await user.click(button('Confirm database startup'))
  await screen.findByText(/Paused at Workspaces/)
  expect(writes()).toHaveLength(1)
})

it('stops after the current request if the operator closes the panel', async () => {
  const { data, user, open, server, writes, fetcher } = setupPrimary()
  let finish!: (response: Response) => void
  data.respond = () => new Promise(resolve => { finish = resolve })
  await open()
  await user.click(await screen.findByRole('button', { name: label }))
  await user.click(button('Confirm database startup'))
  await waitFor(() => expect(writes()).toHaveLength(1))
  await user.click(button('Hide reservations'))
  expect(screen.queryByRole('button', { name: label })).toBeNull()
  finish(json(server))
  await fetcher.mock.results.find((_, i) => fetcher.mock.calls[i][1]?.method)?.value
  await open()
  await screen.findByRole('button', { name: label })
  expect(writes()).toHaveLength(1)
})

it('resumes a stopped database with the replacement certificates and original seed', async () => {
  const { data, open, server, run, seed, user, writes } = setupPrimary()
  data.dcs = []
  data.trust[0].id = '9'.repeat(32)
  run.trustId = data.trust[0].id
  const base = serversPath + '/' + server.id
  data.respond = url => {
    if (url === base + '/verify') return json(server)
    if (url === '/api/ha/trust/' + run.trustId + '/verify') return json(data.trust[0])
    if (url === base + '/dcs') { data.dcs.push(run); return json(run) }
    if (url === base + '/seed/verify') return json(seed)
    if (url === base + '/primary') return json({}, 503)
    throw new Error('Unexpected request')
  }
  await open()
  await waitFor(() => expect(button(label)).toBeEnabled())
  await user.click(button(label))
  await user.click(button('Confirm database startup'))
  await screen.findByText(/Paused at Patroni primary A/)
  expect(writes().map(([url]) => url)).toEqual([
    base + '/verify', '/api/ha/trust/' + run.trustId + '/verify', base + '/dcs', base + '/seed/verify', base + '/primary',
  ])
})
