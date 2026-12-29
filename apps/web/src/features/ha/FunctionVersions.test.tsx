import { screen, waitFor } from '@testing-library/react'
import { json, setupPrimary } from './haTestFixtures'

const button = (name: string) => screen.getByRole('button', { name })
const old = 'a'.repeat(64)
const next = 'b'.repeat(64)
const select = 'Select echo ' + next.slice(0, 12)
const done = () => new Response(null, { status: 204 })

function setup() {
  const fixture = setupPrimary()
  const { server, open, user } = fixture
  const path = '/api/ha/servers/' + server.id + '/functions'
  const row = { name: 'echo', createdAt: server.createdAt, serverId: server.id, active: true, sha256: old }
  const expand = async () => {
    await open()
    await user.click(await screen.findByRole('button', { name: 'Manage versions' }))
  }
  return { ...fixture, path, row, expand }
}

it('uploads UTF-8 index.ts separately from activation and sends the previously selected digest on rollback and disable', async () => {
  const { data, user, path, row, writes, expand } = setup()
  let versions = [row]
  data.respond = url => {
    const call = writes().length
    if (url === path + '/select') {
      versions = versions.map(v => ({ ...v, active: call === 2 && v.sha256 === next }))
      return done()
    }
    if (url === path && call === 1 && versions.length === 1) {
      versions.push({ ...row, sha256: next, active: false })
      return done()
    }
    return json({ versions })
  }
  await expand()
  const name = await screen.findByLabelText('Function name')
  const file = screen.getByLabelText('Source file')
  await user.type(name, 'health')
  await user.upload(file, new File(['é'.repeat(8193)], 'index.ts'))
  expect(screen.getByText(/Choose a nonempty/)).toBeVisible()
  const source = 'Deno.serve(() => new Response("你好"))'
  await user.upload(file, new File([source], 'index.ts'))
  expect(button('Upload version')).toBeDisabled()
  await user.clear(name)
  await user.type(name, 'echo')
  await user.click(button('Upload version'))
  await waitFor(() => expect(button(select)).toBeEnabled())
  expect(writes()).toHaveLength(1)
  expect(writes()[0][0]).toBe(path)
  expect(JSON.parse(String(writes()[0][1]?.body))).toEqual({ name: 'echo', source })
  await user.click(button(select))
  expect(screen.getByRole('alertdialog')).toHaveTextContent(old)
  await user.click(button('Confirm change'))
  const disable = 'Disable echo ' + next.slice(0, 12)
  await waitFor(() => expect(button(disable)).toBeEnabled())
  expect(JSON.parse(String(writes()[1][1]?.body))).toEqual({ name: 'echo', sha256: next, expected: old })
  await user.click(button(disable))
  await user.click(button('Confirm change'))
  await waitFor(() => expect(button(select)).toBeEnabled())
  expect(JSON.parse(String(writes()[2][1]?.body))).toEqual({ name: 'echo', sha256: '', expected: next })
  expect(screen.queryByText(source)).toBeNull()
})

it('keeps selection locked until every app has stopped, and refreshes after conflict without displaying server details', async () => {
  const { data, user, primary, run, row, path, expand } = setup()
  data.apps = [{ ...primary, id: '9'.repeat(32), primaryId: primary.id, nodeId: run.members[0].nodeId, seat: 'A', rest: 1, functions: 1 }]
  data.respond = url => url === path ? json({ versions: [row, { ...row, sha256: next, active: false }] }) :
    json({ error: { code: 'HA_FUNCTION_CONFLICT', message: 'private-detail' } }, 409)
  await expand()
  await screen.findByText(/Stop all apps for this server/)
  expect(button(select)).toBeDisabled()
  expect(button('Disable echo ' + old.slice(0, 12))).toBeDisabled()
  data.apps = []
  await user.click(button('Refresh versions'))
  await waitFor(() => expect(button(select)).toBeEnabled())
  await user.click(button(select))
  await user.click(button('Confirm change'))
  await screen.findByText(/selection or app state changed/)
  expect(screen.queryByText(/private-detail/)).toBeNull()
})

it('does not expose controls on legacy servers or with a mismatched server history', async () => {
  const { data, user, row, expand, writes } = setup()
  data.respond = () => json({}, 404)
  await expand()
  await screen.findByText(/unavailable on this Manager/)
  data.respond = () => json({ versions: [{ ...row, serverId: 'other' }] })
  await user.click(button('Refresh versions'))
  await screen.findByText(/Cannot confirm function versions/)
  expect(screen.queryByLabelText('Function name')).toBeNull()
  expect(writes()).toHaveLength(0)
})

it('confirms deletion of an unselected Manager version by full digest even while apps run', async () => {
  const { data, user, path, row, primary, run, expand, writes } = setup()
  data.apps = [{ ...primary, id: '9'.repeat(32), primaryId: primary.id, nodeId: run.members[0].nodeId, seat: 'A', rest: 1, functions: 1 }]
  let versions = [row, { ...row, active: false, sha256: next }]
  data.respond = url => {
    if (url === path + '/echo/' + next) {
      versions = [row]
      return done()
    }
    return json({ versions })
  }
  await expand()
  await screen.findByText(/Stop all apps for this server/)
  expect(screen.getByText(/project HS256 JWT/)).toBeVisible()
  expect(screen.queryByRole('button', { name: 'Delete echo ' + old.slice(0, 12) })).toBeNull()
  const remove = 'Delete echo ' + next.slice(0, 12)
  await user.click(button(remove))
  expect(screen.getByRole('alertdialog')).toHaveTextContent(next)
  expect(screen.getByRole('alertdialog')).toHaveTextContent('Files already stored on nodes will remain')
  await user.click(button('Cancel'))
  expect(writes()).toHaveLength(0)
  await user.click(button(remove))
  await user.click(button('Confirm deletion'))
  await screen.findByText(/Version removed from Manager/)
  await screen.findByText(/1\/64 versions/)
  expect(writes()).toHaveLength(1)
  expect(writes()[0][0]).toBe(path + '/echo/' + next)
  expect(writes()[0][1]?.method).toBe('DELETE')
  expect(writes()[0][1]?.body).toBeUndefined()
  expect(screen.queryByRole('button', { name: remove })).toBeNull()
})

it('refreshes the selection when another user activates a version before deletion', async () => {
  const { data, user, path, row, expand } = setup()
  let active = false
  data.respond = url => {
    if (url === path + '/echo/' + next) {
      active = true
      return json({ error: { code: 'HA_FUNCTION_CONFLICT', message: 'private-detail' } }, 409)
    }
    return json({ versions: [{ ...row, sha256: next, active }] })
  }
  await expand()
  const remove = 'Delete echo ' + next.slice(0, 12)
  await user.click(await screen.findByRole('button', { name: remove }))
  await user.click(button('Confirm deletion'))
  await screen.findByText(/selection or app state changed/)
  await screen.findByRole('button', { name: 'Disable echo ' + next.slice(0, 12) })
  expect(screen.queryByRole('button', { name: remove })).toBeNull()
  expect(screen.queryByText(/private-detail/)).toBeNull()
})

it('uploads sibling modules together and rejects a missing entry or duplicate paths', async () => {
  const { data, user, writes, expand } = setup()
  let uploaded = false
  data.respond = () => {
    if (writes().length && !uploaded) { uploaded = true; return done() }
    return json({ versions: [] })
  }
  await expand()
  const picker = screen.getByLabelText('Source file')
  await user.type(screen.getByLabelText('Function name'), 'echo')
  const helper = new File(['export const reply = 1'], 'reply.ts')
  const entry = new File(['import "./reply.ts"'], 'index.ts')
  await user.upload(picker, helper)
  expect(button('Upload version')).toBeDisabled()
  await user.upload(picker, [entry, helper, new File(['a'], 'reply.ts')])
  expect(button('Upload version')).toBeDisabled()
  await user.upload(picker, [helper, entry])
  await user.click(button('Upload version'))
  await screen.findByText(/Version uploaded/)
  expect(JSON.parse(String(writes()[0][1]?.body))).toEqual({
    name: 'echo', files: { 'index.ts': 'import "./reply.ts"', 'reply.ts': 'export const reply = 1' },
  })
})

it('pins the running seat and selects a separate target with the previous digest', async () => {
  const { data, user, path, row, primary, run, expand, writes } = setup()
  const app = { ...primary, id: '9'.repeat(32), primaryId: primary.id, nodeId: run.members[0].nodeId, seat: 'A' as const, rest: 1, functions: 1, requireJwt: true }
  data.apps = [app]
  let rolled = false
  data.respond = url => {
    if (url === path + '/seats') return json({ seats: [{ appId: app.id, seat: 'A', state: 'running', releases: [{ name: 'echo', sha256: old }] }] })
    if (url === path + '/rollout') { rolled = true; return done() }
    return json({ versions: [{ ...row, active: !rolled }, { ...row, sha256: next, active: rolled }] })
  }
  await expand()
  await user.click(await screen.findByRole('button', { name: 'Review seat versions' }))
  await screen.findByText(/Seat A · echo/)
  await user.click(button('Target echo ' + next.slice(0, 12)))
  await user.click(button('Confirm change'))
  await screen.findByText(/restart required/)
  expect(JSON.parse(String(writes()[0][1]?.body))).toEqual({ name: 'echo', sha256: next, expected: old })
  expect(button('Delete echo ' + old.slice(0, 12))).toBeDisabled()
})

it('recovers an interrupted rollout even with no live app rows', async () => {
  const { data, user, path, row, expand, writes } = setup()
  data.apps = []
  data.respond = url => url === path + '/seats'
    ? json({ seats: [], rollout: [{ seat: 'C', name: 'echo', previous: old, target: next, step: 'start-app' }] })
    : json({ versions: [{ ...row, sha256: next, active: true }] })
  await expand()
  await user.click(await screen.findByRole('button', { name: 'Review seat versions' }))
  await screen.findByText(/Last rollout · C · echo .*Start the missing app/)
  expect(writes()).toHaveLength(0)
})

it('rejects a recovery instruction to restore traffic when the app is missing', async () => {
  const { data, user, path, row, expand, writes } = setup()
  data.apps = []
  data.respond = url => url === path + '/seats'
    ? json({ seats: [], rollout: [{ seat: 'A', name: 'echo', previous: old, target: next, step: 'verify' }] })
    : json({ versions: [{ ...row, sha256: next, active: true }] })
  await expand()
  await user.click(await screen.findByRole('button', { name: 'Review seat versions' }))
  await screen.findByText(/Refresh versions to check seat assignments/)
  expect(screen.queryByText(/Last rollout/)).toBeNull()
  expect(writes()).toHaveLength(0)
})

it('requires upstream confirmation and binds the drain to the reviewed gateway and target', async () => {
  const { data, user, path, row, primary, run, expand, writes } = setup()
  const apps = (['A', 'C'] as const).map((seat, i) => ({
    ...primary, id: String(8 + i).repeat(32), primaryId: primary.id, nodeId: run.members[i * 2].nodeId,
    seat, rest: 1, functions: 1, requireJwt: true,
  }))
  data.apps = apps
  data.gateways = apps.map((app, i) => ({ ...app, id: (i ? 'e' : 'd').repeat(32), apps: [app], perSeat: true, localOnly: true }))
  const url = path + '/drain/' + data.gateways[0].id + '/echo/' + next
  data.respond = request => {
    if (request === url.replace('/drain/', '/resume/')) return done()
    if (request === url) { data.gateways = data.gateways.slice(1); return done() }
    if (request === path + '/seats') return json({
      seats: apps.map(a => ({ appId: a.id, seat: a.seat, state: 'running', releases: [{ name: 'echo', sha256: old }] })),
      rollout: apps.map(a => ({ seat: a.seat, name: 'echo', previous: old, target: next,
        ...(data.gateways.some(g => g.seat === a.seat) ? { step: 'drain' } : { step: 'restart-app', drainedId: 'd'.repeat(32) }) })),
    })
    return json({ versions: [{ ...row, sha256: next, active: true }] })
  }
  await expand()
  await user.click(await screen.findByRole('button', { name: 'Review seat versions' }))
  await user.click(await screen.findByRole('button', { name: 'Drain gateway on A' }))
  expect(writes()).toHaveLength(0)
  await user.click(button('Traffic moved, drain gateway'))
  await screen.findByText(/Gateway stopped on A/)
  expect(writes().map(([request]) => request)).toEqual([url])
  await waitFor(() => expect(screen.queryByRole('button', { name: 'Drain gateway on C' })).toBeNull())
  await user.click(await screen.findByRole('button', { name: 'Resume rollout on A' }))
  expect(writes()).toHaveLength(1)
  await user.click(button('Resume this seat'))
  await screen.findByText(/App and gateway verified on A/)
  expect(writes().map(([request]) => request)).toEqual([url, url.replace('/drain/', '/resume/')])
})

it.each([false, true])('pins reviewed seats and a missing gateway on retry (managed=%s)', async managed => {
  const { data, user, path, row, primary, run, expand, writes } = setup()
  const app = { ...primary, id: '9'.repeat(32), primaryId: primary.id, nodeId: run.members[0].nodeId,
    seat: 'A' as const, rest: 1, functions: 1, requireJwt: true }
  data.apps = [app]
  const gateway = 'd'.repeat(32)
  const missing = 'e'.repeat(32)
  data.gateways = [{ ...app, id: gateway, apps: [app], perSeat: true, localOnly: true }]
  const common = { name: 'echo', previous: old, target: next }
  data.respond = request => {
    if (request === path + '/rollout-batch') return json({}, 409)
    if (request === path + '/seats') return json({
      managedEdge: managed, edgeCount: managed ? 2 : 0, seats: [{ appId: app.id, seat: 'A', state: 'running', releases: [{ name: 'echo', sha256: old }] }],
      rollout: [{ ...common, seat: 'A', step: 'drain' }, { ...common, seat: 'C', step: 'start-app', drainedId: missing }],
    })
    return json({ versions: [{ ...row, sha256: next, active: true }] })
  }
  await expand()
  await user.click(await screen.findByRole('button', { name: 'Review seat versions' }))
  await user.click(await screen.findByRole('button', { name: managed ? 'Review managed rollout' : 'Review isolated rollout' }))
  expect(screen.getByRole('alertdialog')).toHaveTextContent(next)
  expect(writes()).toHaveLength(0)
  if (managed) expect(screen.getByRole('alertdialog')).toHaveTextContent('Required upstream confirmations: 2')
  await user.click(button(managed ? 'Start managed rollout' : 'All traffic isolated, start rollout'))
  await screen.findByText(managed ? /Managed rollout not confirmed/ : /Batch incomplete or unconfirmed/)
  expect(writes()).toHaveLength(1)
  expect(writes()[0][0]).toBe(path + '/rollout-batch')
  expect(JSON.parse(String(writes()[0][1]?.body))).toEqual({ ...(managed ? { managed, edgeCount: 2 } : {}), isolated: !managed, name: 'echo', target: next,
    seats: [{ seat: 'A', gateway }, { seat: 'C', gateway: missing }] })
})

it('rolls back to the recorded version using the live and interrupted gateway identities', async () => {
  const { data, user, path, row, primary, run, expand, writes } = setup()
  const app = { ...primary, id: '9'.repeat(32), primaryId: primary.id, nodeId: run.members[0].nodeId,
    seat: 'A' as const, rest: 1, functions: 1, requireJwt: true }
  const gateway = 'd'.repeat(32)
  const drainedId = 'e'.repeat(32)
  const common = { name: 'echo', previous: old, target: next }
  data.apps = [app]
  data.gateways = [{ ...app, id: gateway, apps: [app], perSeat: true, localOnly: true }]
  data.respond = request => {
    if (request === path + '/rollback-batch') return json({}, 409)
    if (request === path + '/seats') return json({
      managedEdge: true, edgeCount: 2, seats: [{ appId: app.id, seat: 'A', state: 'running', releases: [{ name: 'echo', sha256: next }] }],
      rollout: [{ ...common, seat: 'A', step: 'verify' }, { ...common, seat: 'C', step: 'start-app', drainedId }],
    })
    return json({ versions: [{ ...row, sha256: next, active: true }, { ...row, active: false }] })
  }
  await expand()
  await user.click(await screen.findByRole('button', { name: 'Review seat versions' }))
  await user.click(await screen.findByRole('button', { name: 'Review managed rollback' }))
  expect(screen.getByRole('alertdialog')).toHaveTextContent(old)
  expect(screen.getByRole('alertdialog')).toHaveTextContent(next)
  expect(writes()).toHaveLength(0)
  await user.click(button('Start managed rollback'))
  await screen.findByText(/Rollback not confirmed/)
  expect(writes()).toHaveLength(1)
  expect(writes()[0][0]).toBe(path + '/rollback-batch')
  expect(JSON.parse(String(writes()[0][1]?.body))).toEqual({ expected: next,
    batch: { managed: true, edgeCount: 2, isolated: false, name: 'echo', target: old,
      seats: [{ seat: 'A', gateway }, { seat: 'C', gateway: drainedId }] } })
})

it('displays the durable upload receipt after a staged upload', async () => {
  const { data, user, row, writes, expand } = setup()
  const receipt = { ...row, operationId: 'e'.repeat(32), active: false }
  let staged = false
  data.respond = () => {
    if (!staged && writes().length) {
      staged = true
      return json(receipt)
    }
    return json({ versions: staged ? [receipt] : [] })
  }
  await expand()
  await user.type(await screen.findByLabelText('Function name'), 'echo')
  await user.upload(screen.getByLabelText('Source file'), new File(['export default 42'], 'index.ts'))
  await user.click(button('Upload version'))
  await screen.findByText('Upload operation ' + receipt.operationId)
  expect(new Headers(writes()[0][1]?.headers).get('Prefer')).toBe('return=representation')
  expect(writes()).toHaveLength(1)
})
