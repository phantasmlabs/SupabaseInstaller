import { fireEvent, screen, waitFor, within } from '@testing-library/react'
import { allocationsPath, json, reservationId, serversPath, setupServer as setup, stagesPath } from './haTestFixtures'

const allocationPath = allocationsPath + '/' + reservationId
const preparePath = allocationPath + '/server'
const retirePath = serversPath + '/' + reservationId
const checkPath = retirePath + '/verify'
const button = (name: string) => screen.getByRole('button', { name })
const identity = () => within(screen.getByRole('region', { name: 'Server identity' }))
const input = () => screen.getByRole('textbox', { name: 'Server slug' })

it.each([201, 200])('requires explicit preparation and retirement and never reuses a retired ID (HTTP %i)', async status => {
  const { user, data, server, open, writes, serverReads } = setup()
  data.respond = url => {
    if (url === preparePath) {
      data.servers = [server]
      return json(server, status)
    }
    if (url === checkPath) return json(server)
    if (url === retirePath) {
      data.servers = [{ ...server, state: 'retired' }]
      return new Response(null, { status: 204 })
    }
    if (url === allocationPath) {
      data.servers = []
      data.allocations = []
      return new Response(null, { status: 204 })
    }
    throw new Error('unexpected route')
  }
  await screen.findByText('One primary, two standbys')
  expect(serverReads()).toBe(0)
  await open()
  await user.type(await screen.findByRole('textbox', { name: 'Server slug' }), server.slug)
  expect(serverReads()).toBe(1)
  await user.click(button('Prepare server'))
  const dialog = screen.getByRole('alertdialog', { name: 'Prepare this server identity?' })
  expect(dialog).toHaveTextContent('team-1 and api.example.com')
  expect(dialog).toHaveTextContent('encrypts new project keys with its master key and saves them locally in the same transaction as the startup manifest')
  expect(dialog).toHaveTextContent('No keys are displayed, downloaded or sent to Agents.')
  expect(dialog).toHaveTextContent('No services start and no data is migrated.')
  await user.click(button('Cancel'))
  expect(writes()).toHaveLength(0)
  await user.click(button('Prepare server'))
  await user.click(button('Confirm preparation'))
  expect(await screen.findByText('Prepared')).toBeVisible()
  expect(serverReads()).toBe(2)
  expect(identity().getByText(server.manifestSha256)).toBeVisible()
  expect(identity().getByText(/Downloads exclude project keys/)).toBeVisible()
  expect(screen.getByText('Startup plan · Bootstrap')).toBeVisible()
  expect(screen.getAllByText('Startup plan · Standby clone')).toHaveLength(2)
  expect(button('Release allocation')).toBeDisabled()
  expect(screen.queryByRole('textbox', { name: 'Server slug' })).toBeNull()
  await user.click(button('Recheck server'))
  expect(await identity().findByText(/Server manifest verified at/)).toBeVisible()
  expect(serverReads()).toBe(2)
  await user.click(button('Retire server'))
  const retirement = screen.getByRole('alertdialog', { name: 'Retire this server identity?' })
  expect(retirement).toHaveTextContent('permanently invalidates its startup manifest and project keys')
  expect(retirement).toHaveTextContent('removes the encrypted keys from its active records')
  expect(retirement).toHaveTextContent('Existing backups may retain encrypted copies.')
  expect(retirement).toHaveTextContent(/remain reserved until you release/)
  await user.click(button('Cancel'))
  expect(writes()).toHaveLength(2)
  await user.click(button('Retire server'))
  await user.click(button('Confirm retirement'))
  expect(await screen.findByText('Retired')).toBeVisible()
  expect(identity().getByText(/cannot prepare another server/)).toBeVisible()
  expect(screen.queryByRole('button', { name: /Prepare server|Recheck|Download|Retire server/ })).toBeNull()
  expect(serverReads()).toBe(3)
  await user.click(button('Release allocation'))
  expect(screen.getByRole('alertdialog')).toHaveTextContent('The slug team-1 and HTTP host api.example.com will become available.')
  await user.click(button('Confirm release'))
  await screen.findByText('No persistent allocations.')
  expect(serverReads()).toBe(4)
  expect(writes().map(([url, init]) => [url, init?.method, init?.body])).toEqual([
    [preparePath, 'POST', JSON.stringify({ slug: server.slug })], [checkPath, 'POST', undefined],
    [retirePath, 'DELETE', undefined], [allocationPath, 'DELETE', undefined],
  ])
  for (const [, init] of writes()) {
    expect(new Headers(init?.headers).get('X-CSRF-Token')).toBe('csrf')
    expect(init?.credentials).toBe('include')
  }
})

it('uses the unmodified standalone DNS label rule and handles slug conflicts without retrying', async () => {
  const { user, open, data, writes, serverReads } = setup()
  data.respond = () => json({ error: { code: 'HA_SERVER_CONFLICT', message: 'This slug or host is already reserved.' } }, 409)
  await open()
  const field = await screen.findByRole('textbox', { name: 'Server slug' })
  for (const slug of ['', '-prod', 'prod-', 'd.b', 'TEAM', 'prod 1', ' team', 'a'.repeat(64)]) {
    fireEvent.change(field, { target: { value: slug } })
    expect(button('Prepare server')).toBeDisabled()
  }
  expect(field).toHaveAttribute('aria-invalid', 'true')
  for (const slug of ['1', 't'.repeat(63), 'team-1']) {
    fireEvent.change(field, { target: { value: slug } })
    expect(button('Prepare server')).toBeEnabled()
  }
  expect(writes()).toHaveLength(0)
  await user.click(button('Prepare server'))
  await user.click(button('Confirm preparation'))
  expect(await screen.findByText('This slug or host is already reserved.')).toBeVisible()
  expect(input()).toHaveValue('team-1')
  expect(serverReads()).toBe(2)
  expect(writes()).toHaveLength(1)
})

it('reconciles lost responses before enabling release and preserves a retired identity after refresh', async () => {
  const { user, open, data, server, writes } = setup()
  data.respond = url => {
    data.servers = [url === preparePath ? server : { ...server, state: 'retired' }]
    throw new TypeError('Connection interrupted.')
  }
  await open()
  await user.type(await screen.findByRole('textbox', { name: 'Server slug' }), server.slug)
  await user.click(button('Prepare server'))
  await user.click(button('Confirm preparation'))
  expect(await screen.findByText('Preparation could not be confirmed')).toBeVisible()
  expect(screen.getByText('Prepared')).toBeVisible()
  expect(button('Release allocation')).toBeDisabled()
  await user.click(button('Retire server'))
  await user.click(button('Confirm retirement'))
  await screen.findByText('Retirement could not be confirmed')
  expect(screen.getByText('Retired')).toBeVisible()
  await user.click(button('Refresh allocations'))
  await waitFor(() => expect(button('Release allocation')).toBeEnabled())
  expect(screen.queryByRole('button', { name: 'Prepare server' })).toBeNull()
  expect(writes().map(([url]) => url)).toEqual([preparePath, retirePath])
})

it('fails closed on missing cleanup evidence, stale server state, identity mismatch and duplicate records', async () => {
  const { user, open, data, server, commit, writes } = setup()
  commit(true)
  await open()
  expect(await screen.findByRole('button', { name: 'Prepare server' })).toBeDisabled()
  expect(input()).toBeDisabled()
  data.unavailable = stagesPath
  await user.click(button('Refresh stages'))
  await screen.findByText('Staging status unavailable')
  expect(input()).toBeDisabled()
  data.stages = []
  data.unavailable = serversPath
  await user.click(button('Refresh stages'))
  await waitFor(() => expect(input()).toBeEnabled())
  await user.click(button('Refresh allocations'))
  await screen.findByText('Server identities unavailable')
  expect(button('Release allocation')).toBeDisabled()
  expect(screen.queryByRole('button', { name: 'Prepare server' })).toBeNull()
  data.unavailable = ''
  data.servers = [{ ...server, members: server.members.map(m => ({ ...m, generation: 99 })) }]
  await user.click(button('Refresh allocations'))
  await screen.findByText('Server identity mismatch')
  expect(screen.queryByRole('button', { name: 'Retire server' })).toBeNull()
  expect(button('Release allocation')).toBeDisabled()
  data.servers = [server, { ...server, state: 'retired' }]
  await user.click(button('Refresh allocations'))
  await screen.findByText('Server identities unavailable')
  expect(button('Release allocation')).toBeDisabled()
  expect(writes()).toHaveLength(0)
})

it('invalidates a successful verification after a changed manifest, wrong seat or unavailable Agent', async () => {
  const { user, data, server, open, writes } = setup()
  data.servers = [server]
  data.respond = () => json(server)
  await open()
  await user.click(await screen.findByRole('button', { name: 'Recheck server' }))
  await identity().findByText(/Server manifest verified at/)
  for (const changed of [
    { manifestSha256: '0'.repeat(64) },
    { configSha256: '1'.repeat(64) },
    { members: server.members.map(m => ({ ...m, ports: { http: 9999 } })) },
    { members: server.members.map(m => ({ ...m, replicas: { ...m.replicas, auth: 7 } })) },
    { state: 'retired' },
  ]) {
    data.respond = () => json({ ...server, ...changed })
    await user.click(button('Recheck server'))
    expect(await identity().findByText(/server manifest changed/)).toBeVisible()
    expect(identity().queryByText(/Server manifest verified at/)).toBeNull()
  }
  data.respond = () => json({ error: { message: 'An Agent is offline.' } }, 503)
  await user.click(button('Recheck server'))
  expect(await screen.findByText('An Agent is offline.')).toBeVisible()
  expect(button('Retire server')).toBeEnabled()
  expect(button('Release allocation')).toBeDisabled()
  expect(writes().map(([url]) => url)).toEqual(Array(7).fill(checkPath))
})

it('exports only the public manifest fields without performing another request', async () => {
  const { user, data, server, open, writes } = setup()
  const withExtraMetadata = {
    ...server, token: 'ignored', encryptedKeys: 'ignored', members: server.members.map(m => ({ ...m, debug: 'ignored' })),
  }
  data.servers = [withExtraMetadata]
  const click = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => {})
  const makeURL = vi.fn((_blob: Blob) => 'blob:manifest')
  vi.stubGlobal('URL', class extends URL { static createObjectURL = makeURL; static revokeObjectURL = vi.fn() })
  try {
    await open()
    await user.click(await screen.findByRole('button', { name: 'Download manifest' }))
    const reader = new FileReader()
    const result = new Promise<string>((resolve, reject) => {
      reader.onload = () => resolve(String(reader.result))
      reader.onerror = reject
    })
    reader.readAsText(makeURL.mock.calls[0][0])
    expect(JSON.parse(await result)).toEqual(server)
    expect(writes()).toHaveLength(0)
  } finally {
    click.mockRestore()
  }
})

it('clears a previous verification when Manager cannot verify the local project keys', async () => {
  const { user, data, server, open, writes } = setup()
  data.servers = [server]
  data.respond = () => json(server)
  await open()
  await user.click(await screen.findByRole('button', { name: 'Recheck server' }))
  await identity().findByText(/Server manifest verified at/)
  data.respond = () => json({ error: { code: 'HA_SERVER_KEYS_UNAVAILABLE', message: 'The project keys could not be verified.' } }, 503)
  await user.click(button('Recheck server'))
  expect(await identity().findByText('The project keys could not be verified.')).toBeVisible()
  expect(identity().getByText('Server check failed')).toBeVisible()
  expect(identity().queryByText(/Server manifest verified at/)).toBeNull()
  expect(button('Release allocation')).toBeDisabled()
  expect(writes().map(([url]) => url)).toEqual([checkPath, checkPath])
})
