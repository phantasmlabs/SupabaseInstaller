import { screen, waitFor } from '@testing-library/react'
import { json, setupPrimary } from './haTestFixtures'
import type { HAStandby, HASwitch, HAWriter } from './types'

const button = (name: string) => screen.getByRole('button', { name })
const find = (name: string) => screen.findByRole('button', { name })

function setup(remaining?: number) {
  const fixture = setupPrimary(remaining)
  const { primary, data, run } = fixture
  data.primaries = [primary]
  const b: HAStandby = { ...primary, id: '4'.repeat(32), primaryId: primary.id, seat: 'B', nodeId: run.members[1].nodeId }
  data.standbys = [b, { ...b, id: '5'.repeat(32), seat: 'C', nodeId: run.members[2].nodeId }]
  const a: HAWriter = { ...b, id: '6'.repeat(32), seat: 'A', nodeId: run.members[0].nodeId, port: 5432 }
  const c: HAWriter = { ...a, id: '7'.repeat(32), seat: 'C', nodeId: run.members[2].nodeId }
  const active: HASwitch = { ...primary, id: '8'.repeat(32), primaryId: primary.id, leader: 'B', target: 'B', state: 'active' }
  return { ...fixture, a, c, active }
}

it('starts and checks private proxies on planned seats, allows switching and pins standby shutdown until both stop', async () => {
  const { user, open, data, a, c, writes, server } = setup()
  const start = '/api/ha/servers/' + server.id + '/writers/'
  const item = '/api/ha/writers/'
  data.respond = url => {
    for (const w of [a, c]) {
      if (url === start + w.seat) {
        data.writers = [...data.writers, w]
        return json({ ...w, token: 'private-value' }, 201)
      }
      if (url === item + w.id + '/verify') return json(w)
      if (url === item + w.id) {
        data.writers = data.writers.filter(row => row.id !== w.id)
        return new Response(null, { status: 204 })
      }
    }
    throw new Error('Unexpected proxy request.')
  }
  await open()
  await user.click(await find('Start proxy A'))
  expect(screen.getByRole('alertdialog')).toHaveTextContent('writer-a:5432')
  await user.click(button('Cancel'))
  expect(writes()).toHaveLength(0)
  expect(screen.queryByText('Start proxy B')).toBeNull()
  for (const w of [a, c]) {
    await user.click(button('Start proxy ' + w.seat))
    await user.click(button('Confirm proxy ' + w.seat + ' startup'))
    await waitFor(() => expect(button('Recheck proxy ' + w.seat)).toBeEnabled())
    expect(button('Stop standby B')).toBeDisabled()
    expect(button('Stop standby C')).toBeDisabled()
    expect(button('Switch to B')).toBeEnabled()
    expect(screen.queryByText(/private-value/)).toBeNull()
  }
  await user.click(button('Recheck proxy C'))
  await screen.findByText(/Proxy verified at/)
  for (const w of [a, c]) {
    await waitFor(() => expect(button('Stop proxy ' + w.seat)).toBeEnabled())
    await user.click(button('Stop proxy ' + w.seat))
    await user.click(button('Confirm proxy ' + w.seat + ' shutdown'))
    await screen.findByText('Proxy ' + w.seat + ' stopped.')
    if (w === a) expect(button('Stop standby C')).toBeDisabled()
  }
  await waitFor(() => expect(button('Stop standby C')).toBeEnabled())
  expect(writes().map(([url, init]) => [url, init?.method, init?.body])).toEqual([
    [start + 'A', 'POST', undefined], [start + 'C', 'POST', undefined], [item + c.id + '/verify', 'POST', undefined],
    [item + a.id, 'DELETE', undefined], [item + c.id, 'DELETE', undefined],
  ])
})

it('permits proxy shutdown while a switch is pending but blocks startup and verification', async () => {
  const { data, a, active, open } = setup()
  data.writers = [a]
  data.switches = [{ ...active, leader: 'A', state: 'switching' }]
  await open()
  expect(await find('Retry switch to B')).toBeEnabled()
  expect(await find('Stop proxy A')).toBeEnabled()
  expect(button('Start proxy C')).toBeDisabled()
  expect(button('Recheck proxy A')).toBeDisabled()
})

it('detects a wrong-seat receipt and still allows rechecking after a handoff', async () => {
  const { user, data, a, c, active, open } = setup()
  data.writers = [a]
  data.switches = [active]
  data.respond = () => json({ ...c, password: 'private-value' })
  await open()
  await user.click(await find('Recheck proxy A'))
  await screen.findByText('Proxy check failed')
  expect(screen.queryByText(/private-value/)).toBeNull()
  expect(button('Return to A')).toBeEnabled()
  expect(button('Start proxy C')).toBeEnabled()
})

it('blocks standby shutdown when proxy status is inconsistent and recovers after refresh', async () => {
  const { user, data, a, open } = setup()
  data.writers = [{ ...a, seat: 'B', nodeId: 'node-b' }]
  await open()
  await screen.findByText('Cannot confirm writer proxies')
  expect(button('Stop standby C')).toBeDisabled()
  data.writers = [a, a]
  await user.click(button('Refresh proxies'))
  await waitFor(() => expect(button('Refresh proxies')).toBeEnabled())
  expect(button('Stop standby C')).toBeDisabled()
  data.writers = []
  await user.click(button('Refresh proxies'))
  await waitFor(() => expect(button('Stop standby C')).toBeEnabled())
})

it('allows retrying an interrupted stop after certificate expiry', async () => {
  const { data, a, open, user } = setup(-60_000)
  data.writers = [{ ...a, state: 'stopping' }]
  data.respond = () => {
    data.writers = []
    return new Response(null, { status: 204 })
  }
  await open()
  await user.click(await find('Retry proxy A shutdown'))
  await user.click(button('Confirm proxy A shutdown'))
  await screen.findByText('Proxy A stopped.')
  expect(button('Start proxy A')).toBeDisabled()
  expect(button('Stop standby B')).toBeEnabled()
})

it('preserves standby controls when an older Manager lacks proxy support', async () => {
  const { data, open } = setup()
  data.writerStatus = 404
  await open()
  await waitFor(() => expect(button('Stop standby B')).toBeEnabled())
  expect(screen.queryByText('Private writer proxies')).toBeNull()
})

it('shows a multi-host route only after verifying every planned proxy against the recorded leader', async () => {
  const { open, user, data, primary, a, c, active } = setup()
  data.writers = [c, a]
  data.switches = [active]
  const receipt = { primaryId: primary.id, serverId: primary.serverId, systemId: primary.systemId, seat: 'B',
    port: 5432, checkedAt: primary.createdAt, ids: [a.id, c.id], hosts: ['writer-a', 'writer-c'] }
  data.respond = url => {
    expect(url).toBe('/api/ha/primaries/' + primary.id + '/writer-routes')
    return json(receipt)
  }
  await open()
  await user.click(await find('Check all routes'))
  await screen.findByText(/host=writer-a,writer-c port=5432 sslmode=verify-full target_session_attrs=read-write/)
  receipt.seat = 'A'
  await user.click(button('Check all routes'))
  await screen.findByText(/Could not verify every route/)
  expect(screen.queryByText(/host=writer-a/)).toBeNull()
})

it('runs private apps on a non-writer seat, pins proxies and allows planned switching until shutdown retry succeeds', async () => {
  const { user, open, data, a, c, writes, server } = setup()
  data.writers = [a, c]
  const app = { ...data.standbys[0], id: '9'.repeat(32), rest: 1, functions: 1 }
  const start = '/api/ha/servers/' + server.id + '/apps/B'
  const item = '/api/ha/apps/' + app.id
  let retry = false
  data.respond = url => {
    if (url === start) {
      data.apps = [app]
      return json(app, 201)
    }
    if (url === item + '/verify') return json(app)
    if (url === item && !retry) {
      retry = true
      data.apps = [{ ...app, state: 'stopping' }]
      return json({ code: 'HA_APP_CLEANUP_PENDING', message: 'hidden-detail' }, 409)
    }
    if (url === item) {
      data.apps = []
      return new Response(null, { status: 204 })
    }
    throw new Error('Unexpected apps request.')
  }
  await open()
  await user.click(await find('Start apps B'))
  expect(screen.getByRole('alertdialog')).toHaveTextContent('PostgREST × 1 · Functions × 1')
  await user.click(button('Confirm apps B startup'))
  await waitFor(() => expect(button('Recheck apps B')).toBeEnabled())
  expect(button('Stop proxy A')).toBeDisabled()
  expect(button('Stop proxy C')).toBeDisabled()
  expect(button('Switch to B')).toBeEnabled()
  await user.click(button('Recheck apps B'))
  await screen.findByText(/Apps verified at/)
  await user.click(button('Stop apps B'))
  await user.click(button('Confirm apps B shutdown'))
  await waitFor(() => expect(button('Retry apps B shutdown')).toBeEnabled())
  expect(screen.queryByText(/hidden-detail/)).toBeNull()
  expect(button('Stop proxy A')).toBeDisabled()
  await user.click(button('Retry apps B shutdown'))
  await user.click(button('Confirm apps B shutdown'))
  await screen.findByText('Apps B stopped.')
  await waitFor(() => expect(button('Stop proxy A')).toBeEnabled())
  expect(writes().map(([url, init]) => [url, init?.method])).toEqual([
    [start, 'POST'], [item + '/verify', 'POST'], [item, 'DELETE'], [item, 'DELETE'],
  ])
})

it('blocks proxy removal when application replicas disagree with the server plan', async () => {
  const { open, data, a, c } = setup()
  data.writers = [a, c]
  data.apps = [{ ...a, id: '9'.repeat(32), rest: 2, functions: 1 }]
  await open()
  await screen.findByText('Cannot confirm private applications')
  expect(button('Stop proxy A')).toBeDisabled()
  expect(screen.queryByText('Start apps B')).toBeNull()
})

it('allows app cleanup with missing proxies but requires every proxy before checking or starting apps', async () => {
  const { user, open, data, a, c, active } = setup()
  data.writers = [a]
  data.switches = [active]
  const app = { ...a, id: '9'.repeat(32), rest: 1, functions: 1 }
  data.apps = [app]
  data.respond = () => json({ ...app, functions: 101, password: 'hidden-detail' })
  await open()
  expect(await find('Stop apps A')).toBeEnabled()
  expect(button('Recheck apps A')).toBeDisabled()
  expect(button('Start apps C')).toBeDisabled()
  data.writers = [a, c]
  await user.click(button('Refresh proxies'))
  await waitFor(() => expect(button('Recheck apps A')).toBeEnabled())
  await user.click(button('Recheck apps A'))
  await screen.findByText('Apps check failed')
  expect(screen.queryByText(/hidden-detail/)).toBeNull()
  expect(button('Return to A')).toBeEnabled()
})

it('downloads only a verified private gateway snapshot for the visible apps', async () => {
  const { user, open, data, a, c, primary } = setup()
  data.writers = [a, c]
  const app = { ...data.standbys[0], id: '9'.repeat(32), rest: 1, functions: 1 }
  data.apps = [app]
  let changed = true
  data.respond = url => {
    expect(url).toBe('/api/ha/primaries/' + primary.id + '/app-gateway')
    return json({ primaryId: primary.id, appIds: [changed ? a.id : app.id], config: { static_resources: {} } })
  }
  const click = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => {})
  vi.stubGlobal('URL', class extends URL { static createObjectURL = () => 'blob:gateway'; static revokeObjectURL = vi.fn() })
  try {
    await open()
    await user.click(await find('Download private Envoy config'))
    await screen.findByText(/Cannot confirm gateway routes/)
    expect(click).not.toHaveBeenCalled()
    changed = false
    await user.click(button('Download private Envoy config'))
    await waitFor(() => expect(click).toHaveBeenCalledTimes(1))
  } finally {
    click.mockRestore()
    vi.unstubAllGlobals()
  }
})

function gatewaySetup() {
  const fixture = setup()
  const { data, a, c } = fixture
  data.writers = [a, c]
  const app = { ...data.standbys[0], id: '9'.repeat(32), rest: 1, functions: 1 }
  const second = { ...c, id: '0'.repeat(32), rest: 1, functions: 1 }
  data.apps = [app, second]
  const gateway = { ...app, id: 'd'.repeat(32), apps: [app, second] }
  return { ...fixture, gateway }
}

it('manages a single private gateway on an active seat and pins app changes through shutdown retries', async () => {
  const { data, gateway, open, user, writes, server } = gatewaySetup()
  const start = '/api/ha/servers/' + server.id + '/gateways/B'
  const item = '/api/ha/gateways/' + gateway.id
  let retry = false
  data.respond = url => {
    if (url === start) {
      data.gateways = [gateway]
      return json(gateway, 201)
    }
    if (url === item + '/verify') return json(gateway)
    if (url === item && !retry) {
      retry = true
      data.gateways = [{ ...gateway, state: 'stopping' }]
      return json({ error: { code: 'HA_GATEWAY_CLEANUP_PENDING', message: 'private-detail' } }, 503)
    }
    if (url === item) {
      data.gateways = []
      return new Response(null, { status: 204 })
    }
    throw new Error('Unexpected gateway request.')
  }
  await open()
  await user.click(await find('Start gateway on B'))
  expect(screen.getByRole('alertdialog')).toHaveTextContent('node-b and route requests to seats B, C')
  await user.click(button('Cancel'))
  expect(writes()).toHaveLength(0)
  expect(screen.queryByText('Start gateway on A')).toBeNull()
  await user.click(button('Start gateway on B'))
  await user.click(button('Confirm gateway startup'))
  await waitFor(() => expect(button('Recheck gateway')).toBeEnabled())
  expect(button('Start apps A')).toBeDisabled()
  expect(button('Stop apps B')).toBeDisabled()
  expect(button('Stop apps C')).toBeDisabled()
  expect(button('Recheck apps C')).toBeEnabled()
  expect(screen.queryByText('Start gateway on C')).toBeNull()
  await user.click(button('Recheck gateway'))
  await waitFor(() => expect(button('Stop gateway')).toBeEnabled())
  await user.click(button('Stop gateway'))
  await user.click(button('Confirm gateway shutdown'))
  await waitFor(() => expect(button('Retry gateway shutdown')).toBeEnabled())
  expect(screen.queryByText(/private-detail/)).toBeNull()
  expect(button('Stop apps C')).toBeDisabled()
  await user.click(button('Retry gateway shutdown'))
  await user.click(button('Confirm gateway shutdown'))
  await screen.findByText('Gateway stopped.')
  await waitFor(() => expect(button('Stop apps C')).toBeEnabled())
  expect(writes().map(([url, init]) => [url, init?.method])).toEqual([
    [start, 'POST'], [item + '/verify', 'POST'], [item, 'DELETE'], [item, 'DELETE'],
  ])
})

it('rejects a gateway response from another application generation', async () => {
  const { data, gateway, open, user } = gatewaySetup()
  data.gateways = [gateway]
  data.respond = () => json({ ...gateway, apps: [gateway.apps[0]], detail: 'private-detail' })
  await open()
  await user.click(await find('Recheck gateway'))
  await screen.findByText('Gateway check could not be confirmed')
  expect(screen.queryByText(/private-detail/)).toBeNull()
  expect(screen.queryByText(/Gateway verified/)).toBeNull()
})

it('blocks app changes on ambiguous gateway status, but honors legacy Managers without gateway support', async () => {
  const { data, gateway, open, user } = gatewaySetup()
  data.gatewayStatus = 404
  await open()
  await waitFor(() => expect(button('Stop apps B')).toBeEnabled())
  expect(screen.queryByText('Start gateway on B')).toBeNull()
  data.gatewayStatus = 200
  data.gateways = [gateway, { ...gateway, id: 'e'.repeat(32), seat: 'C', nodeId: 'node-c' }]
  await user.click(button('Refresh apps'))
  await screen.findByText('Cannot confirm the managed gateway')
  expect(button('Stop apps B')).toBeDisabled()
  expect(button('Start apps A')).toBeDisabled()
})

it('manages two independent gateways, retains errors by seat and releases apps only after the last stop', async () => {
  const { data, gateway, open, user, server } = gatewaySetup()
  const b = { ...gateway, perSeat: true }
  const c = { ...b, seat: 'C' as const, nodeId: 'node-c', id: 'e'.repeat(32) }
  const path = '/api/ha/gateways/'
  data.gateways = [b]
  data.respond = url => {
    if (url === '/api/ha/servers/' + server.id + '/gateways/C') {
      data.gateways = [c, b]
      return json(c, 201)
    }
    if (url === path + b.id + '/verify') return json({ ...b, perSeat: false })
    if (url === path + c.id + '/verify') return json(c)
    if (url === path + b.id || url === path + c.id) {
      data.gateways = data.gateways.filter(g => url !== path + g.id)
      return new Response(null, { status: 204 })
    }
    throw new Error('Unexpected gateway request.')
  }
  await open()
  await user.click(await find('Start gateway on C'))
  await user.click(button('Confirm gateway startup'))
  await waitFor(() => expect(button('Recheck gateway C')).toBeEnabled())
  expect(button('Check all gateways')).toBeEnabled()
  expect(screen.getByText('managed-gateway-b:8080')).toBeInTheDocument()
  expect(screen.getByText('managed-gateway-c:8080')).toBeInTheDocument()
  await user.click(button('Recheck gateway B'))
  await screen.findByText('Gateway check could not be confirmed')
  await user.click(button('Recheck gateway C'))
  await waitFor(() => expect(button('Stop gateway B')).toBeEnabled())
  expect(screen.getByRole('group', { name: 'Gateway B' })).toHaveTextContent('Gateway check could not be confirmed')
  expect(screen.getByRole('group', { name: 'Gateway C' })).toHaveTextContent('Gateway verified at')
  await user.click(button('Stop gateway B'))
  expect(screen.getByRole('alertdialog')).toHaveTextContent('Other gateways will remain in place')
  await user.click(button('Confirm gateway shutdown'))
  await waitFor(() => expect(button('Start gateway on B')).toBeEnabled())
  expect(screen.queryByText('Check all gateways')).toBeNull()
  expect(button('Stop apps B')).toBeDisabled()
  expect(button('Start apps A')).toBeDisabled()
  await user.click(button('Stop gateway C'))
  expect(screen.getByRole('alertdialog')).toHaveTextContent('Stopping the last gateway')
  await user.click(button('Confirm gateway shutdown'))
  await waitFor(() => expect(button('Stop apps B')).toBeEnabled())
})

it('rejects mixed legacy and per-seat gateway ownership', async () => {
  const { data, gateway, open } = gatewaySetup()
  data.gateways = [gateway, { ...gateway, perSeat: true, seat: 'C', nodeId: 'node-c', id: 'e'.repeat(32) }]
  await open()
  await screen.findByText('Cannot confirm the managed gateway')
  expect(button('Stop apps C')).toBeDisabled()
})

it('reports partial gateway health and drops stale observations after a mismatched response', async () => {
  const { data, gateway, open, user } = gatewaySetup()
  const b = { ...gateway, perSeat: true }
  const c = { ...b, seat: 'C' as const, nodeId: 'node-c', id: 'e'.repeat(32) }
  data.gateways = [c, b]
  let stale = false
  data.respond = url => {
    expect(url).toBe('/api/ha/primaries/' + gateway.primaryId + '/gateway-routes')
    return json({ primaryId: gateway.primaryId, checkedAt: new Date().toISOString(), routes: [
      { id: b.id, seat: 'B', verified: false },
      { id: stale ? b.id : c.id, seat: 'C', verified: true },
    ] })
  }
  await open()
  await user.click(await find('Check all gateways'))
  await screen.findByText(/Verified 1 of 2 gateways/)
  expect(screen.getByText('B · Unconfirmed')).toBeInTheDocument()
  expect(screen.getByText('C · Verified')).toBeInTheDocument()
  stale = true
  await user.click(button('Check all gateways'))
  await screen.findByText(/Could not confirm gateway placement/)
  expect(screen.queryByText(/Verified 1 of 2 gateways/)).toBeNull()
})

it('confirms one batch and verifies the returned application seats', async () => {
  const { user, open, data, a, c, server } = setup()
  data.writers = [a, c]
  data.respond = url => {
    expect(url).toBe('/api/ha/servers/' + server.id + '/app-batches/ABC')
    data.apps = server.members.map(({ seat, nodeId }, i) => ({
      ...data.standbys[0], seat, nodeId, id: String(i + 7).repeat(32), rest: 1, functions: 1,
    }))
    return json({ apps: data.apps })
  }
  await open()
  await user.click(await find('Start or verify apps ABC'))
  await user.click(button('Confirm batch startup'))
  await screen.findByText('Application seats verified.')
})

it('shows partial log counts without rendering raw log fields', async () => {
  const { user, open, data, a, c, server } = setup()
  data.writers = [a, c]
  data.apps = data.standbys.map(s => ({ ...s, id: s.seat === 'B' ? '8'.repeat(32) : '9'.repeat(32), rest: 1, functions: 1 }))
  const counts = { lines: 5, errors: 2, warnings: 1 }
  data.respond = url => {
    expect(url).toBe('/api/ha/servers/' + server.id + '/app-logs')
    return json({ seats: data.apps.map(row => ({ seat: row.seat, nodeId: row.nodeId, appId: row.id,
      raw: 'secret text', repeated: row.seat === 'B' ? 2 : 0, counts: row.seat === 'B' ? { rest: counts, functions: counts } : undefined })) })
  }
  await open()
  await user.click(await find('Check log counts'))
  await screen.findByText(/PostgREST 5 lines, 2 errors/)
  expect(screen.getByText(/Functions across 1 of 2 seats · 3 lines after removing 2 repeated event IDs/)).toBeVisible()
  expect(screen.getByText(/Logs unavailable/)).toBeVisible()
  expect(screen.queryByText(/secret text/)).toBeNull()
})

it('keeps the other application seat available for maintenance with a seat-only gateway', async () => {
  const { data, gateway, open, user, server } = gatewaySetup()
  const local = { ...gateway, perSeat: true, localOnly: true, apps: [gateway.apps[0]] }
  data.respond = url => {
    expect(url).toBe('/api/ha/servers/' + server.id + '/gateways/B/local')
    data.gateways = [local]
    return json(local, 201)
  }
  await open()
  await user.click(await find('Start seat-only gateway on B'))
  expect(screen.getByRole('alertdialog')).toHaveTextContent('Route only to applications on seat B')
  await user.click(button('Confirm gateway startup'))
  await waitFor(() => expect(button('Recheck gateway B')).toBeEnabled())
  expect(button('Stop apps B')).toBeDisabled()
  expect(button('Stop apps C')).toBeEnabled()
  expect(button('Start local gateway on C')).toBeEnabled()
})

it('starts a seat with fewer replicas and shows the running counts', async () => {
  const { user, open, data, a, c, writes, server, allocation } = setup()
  data.writers = [a, c]
  allocation.plan.services = allocation.plan.services.map(service =>
    ['postgrest', 'functions'].includes(service.name) ? { ...service, replicas: [1, 3, 1] } : service)
  Object.assign(server.members[1].replicas, { postgrest: 3, functions: 3 })
  const app = { ...data.standbys[0], id: '9'.repeat(32), rest: 2, functions: 1 }
  data.respond = () => {
    data.apps = [app]
    return json(app, 201)
  }
  await open()
  await user.selectOptions(await screen.findByLabelText('PostgREST replicas B'), '2')
  await user.selectOptions(screen.getByLabelText('Functions replicas B'), '1')
  await user.click(button('Start apps B'))
  expect(screen.getByRole('alertdialog')).toHaveTextContent('PostgREST × 2 · Functions × 1')
  await user.click(button('Confirm apps B startup'))
  await waitFor(() => expect(button('Recheck apps B')).toBeEnabled())
  expect(screen.getByText('PostgREST × 2 · Functions × 1')).toBeVisible()
  expect(writes()[0][0]).toBe('/api/ha/servers/' + server.id + '/apps/B/replicas')
  expect(JSON.parse(String(writes()[0][1]?.body))).toEqual({ rest: 2, functions: 1 })
})

it('reviews a managed scale batch and reuses the saved gateway IDs after interruption', async () => {
  const { data, gateway, open, user, server, allocation, writes } = gatewaySetup()
  allocation.plan.services = allocation.plan.services.map(service =>
    ['postgrest', 'functions'].includes(service.name) ? { ...service, replicas: [1, 3, 1] } : service)
  Object.assign(server.members[1].replicas, { postgrest: 3, functions: 3 })
  const b = { ...gateway, localOnly: true, perSeat: true, apps: [gateway.apps[0]] }
  const c = { ...b, id: 'e'.repeat(32), nodeId: 'node-c', seat: 'C' as const, apps: [gateway.apps[1]] }
  data.gateways = [c, b]
  const target = { edgeCount: 2, seats: [
    { seat: 'B', gateway: b.id, rest: 2, functions: 1 },
    { seat: 'C', gateway: c.id, rest: 1, functions: 1 },
  ] }
  let call = 0
  data.respond = url => {
    expect(url).toBe('/api/ha/servers/' + server.id + '/scale-batch')
    switch (++call) {
      case 1: return json({ edgeCount: 2, pending: null })
      case 2: return json({ error: { code: 'HA_SCALE_INCOMPLETE' } }, 409)
      case 3: return json({ edgeCount: 2, pending: target })
      default: return new Response(null, { status: 204 })
    }
  }
  await open()
  await user.click(await find('Scale running replicas'))
  await user.selectOptions(await screen.findByLabelText('PostgREST target B'), '2')
  await user.click(button('Review scaling'))
  expect(writes()).toHaveLength(0)
  await user.click(button('Start scaling'))
  await screen.findByText(/Scaling unconfirmed/)
  await waitFor(() => expect(button('Scale running replicas')).toBeEnabled())
  await user.click(button('Scale running replicas'))
  await user.click(await find('Resume scaling'))
  await screen.findByText('Replica targets verified.')
  expect(writes().map(([, init]) => JSON.parse(String(init?.body)))).toEqual([target, target])
})
