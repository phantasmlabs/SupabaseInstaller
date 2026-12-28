import { QueryClient } from '@tanstack/react-query'
import { sessionQueryOptions } from './session'

it('keeps one view across CSRF rotation but discards results on a new session or capability change', async () => {
  const client = new QueryClient()
  let session = { username: 'owner', viewId: 'one', role: 'admin', csrfToken: 'first' }
  vi.stubGlobal('fetch', vi.fn(async () => Response.json(session)))
  const refresh = () => client.fetchQuery(sessionQueryOptions())
  await refresh()
  const key = ['project-functions', 'shop']
  client.setQueryData(key, ['example'])
  session = { ...session, csrfToken: 'second' }
  await refresh()
  expect(client.getQueryData(key)).toEqual(['example'])
  session = { ...session, viewId: 'two' }
  await refresh()
  expect(client.getQueryData(key)).toBeUndefined()
  client.setQueryData(key, ['another'])
  session = { ...session, role: 'viewer' }
  await refresh()
  expect(client.getQueryData(key)).toBeUndefined()
  client.clear()
})
