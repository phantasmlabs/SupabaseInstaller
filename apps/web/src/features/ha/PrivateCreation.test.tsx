import { screen, waitFor } from '@testing-library/react'
import { allocationsPath, json, setupServer } from './haTestFixtures'

const button = (name: string) => screen.getByRole('button', { name })

it.each(['fresh', 'resume', 'mismatch'])('checks private creation confirmation and receipt for %s', async mode => {
  const { data, server, open, writes, user } = setupServer()
  if (mode !== 'fresh') data.servers = [server]
  data.respond = () => {
    data.servers = [server]
    return json({ serverId: mode === 'mismatch' ? 'other' : server.id, slug: server.slug, state: 'private-ready' })
  }
  await open()
  if (mode === 'fresh') await user.type(await screen.findByLabelText('Server slug'), server.slug)
  await waitFor(() => expect(button('Create or resume private cluster')).toBeEnabled())
  await user.click(button('Create or resume private cluster'))
  expect(button('Confirm private creation')).toBeDisabled()
  expect(writes()).toHaveLength(0)
  await user.type(screen.getByLabelText('Type CREATE team-1'), 'CREATE team-1')
  await user.click(button('Confirm private creation'))
  await screen.findByText(mode === 'mismatch' ? /Creation could not be confirmed/ : /Private startup confirmed/)
  expect(writes()).toHaveLength(1)
  const [path, init] = writes()[0]
  expect(path).toBe(allocationsPath + '/' + server.id + '/create')
  expect(init?.method).toBe('POST')
  expect(JSON.parse(String(init?.body))).toEqual({ slug: server.slug, confirm: 'CREATE team-1' })
})
