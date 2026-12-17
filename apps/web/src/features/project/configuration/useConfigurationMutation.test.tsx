import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { act, renderHook, waitFor } from '@testing-library/react'
import type { PropsWithChildren } from 'react'
import { useConfigurationMutation } from './useConfigurationMutation'

const endpoints = [
  ['general', undefined, 'general', 'general.siteUrl', 'siteUrl'],
  ['network', undefined, 'network', 'network.managedTls.certificateName', 'managedTls.certificateName'],
  ['smtp', undefined, 'smtp', 'auth.smtp.password', 'password'],
  ['oauth', 'google', 'oauth/google', 'auth.oauth.google.secret', 'secret'],
  ['oauth', 'azure', 'oauth/azure', 'oauth.azure.fields.url', 'fields.url'],
  ['oauth', 'github', 'oauth/github', 'auth.oauth.github.clientId', 'clientId'],
] as const

it.each(endpoints)('keeps %s/%s mutation errors field-local and invalidates only the edited project after success', async (
  section, provider, endpoint, fieldPath, expectedField,
) => {
  const project = 'bee'
  const client = new QueryClient()
  const wrapper = ({ children }: PropsWithChildren) => <QueryClientProvider client={client}>{children}</QueryClientProvider>
  const fetcher = vi.fn()
    .mockResolvedValueOnce(Response.json({
      error: { code: 'INVALID_CONFIGURATION', message: 'Invalid configuration', fields: { [fieldPath]: 'Field diagnostic' } },
    }, { status: 422 }))
    .mockResolvedValueOnce(Response.json({ projectId: project, operationId: 'queued' }, { status: 202 }))
  vi.stubGlobal('fetch', fetcher)
  const invalidate = vi.spyOn(client, 'invalidateQueries')
  const onQueued = vi.fn()
  const onError = vi.fn()
  const setError = vi.fn()
  const { result } = renderHook(() => useConfigurationMutation(project, 7, onQueued, onError), { wrapper })
  const request = {
    section, provider, labels: ['field'], services: [], impact: 'none' as const, setError,
    value: { secretSet: true, secret: { action: '', value: 'discarded during serialization' } },
  }
  await act(async () => {
    await expect(result.current.mutateAsync(request)).rejects.toThrow('Invalid configuration')
  })
  expect(setError).toHaveBeenCalledExactlyOnceWith(expectedField, 'Field diagnostic')
  expect(onError).toHaveBeenCalledOnce()
  expect(onQueued).not.toHaveBeenCalled()
  expect(invalidate).not.toHaveBeenCalled()

  await act(async () => { await result.current.mutateAsync(request) })
  await waitFor(() => expect(onQueued).toHaveBeenCalledOnce())
  expect(invalidate.mock.calls).toEqual([
    [{ queryKey: ['project-configuration', project] }],
    [{ queryKey: ['project', project] }],
  ])
  expect(fetcher.mock.calls.map(([path, init]) => [path, init.method, JSON.parse(init.body)])).toEqual(
    Array.from({ length: 2 }, () => [
      `/api/projects/${project}/configuration/${endpoint}`, 'PATCH',
      { value: { secretSet: true, secret: { action: 'retain' } } },
    ]),
  )
})
