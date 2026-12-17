import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { useForm } from 'react-hook-form'
import { defaultConfiguration, type ProjectForm } from '../projectSchema'
import { SecurityIntegrationsStep } from './SecurityIntegrationsStep'

function IntegrationForm({ configuration }: { configuration: ProjectForm['configuration'] }) {
  const form = useForm<ProjectForm>({ defaultValues: { preset: 'STANDARD', configuration } })
  return <>
    <SecurityIntegrationsStep form={form} />
    <output aria-label="Integration values">{JSON.stringify(form.watch('configuration'))}</output>
  </>
}

function configuration() {
  return defaultConfiguration('STANDARD') as ProjectForm['configuration']
}

function snapshot(): ProjectForm['configuration'] {
  return JSON.parse(screen.getByLabelText('Integration values').textContent!)
}

const storageModule = 'Storage & Image Transformation'
it.each([
  ['0', 'local'],
  ['5121', 'local'],
  ['1.5', 'local'],
  ['0', 'disable'],
  ['5121', 'disable'],
  ['1.5', 'disable'],
] as const)('repairs invalid upload input %s on the %s transition', async (raw, transition) => {
  vi.stubGlobal('PointerEvent', MouseEvent)
  const initial = configuration()
  initial.storage = { ...initial.storage, backend: 'r2', region: 'auto', forcePathStyle: true }
  const user = userEvent.setup()
  render(<IntegrationForm configuration={initial} />)

  const limit = screen.getByLabelText('Upload limit (MiB)')
  fireEvent.change(limit, { target: { value: raw } })
  expect(limit).toHaveAttribute('aria-invalid', 'true')
  expect(snapshot().storage.uploadFileSizeLimit).toBeNull()
  if (transition === 'local') {
    await user.click(screen.getByRole('combobox', { name: 'Storage backend' }))
    await user.click(await screen.findByRole('option', { name: 'Local filesystem' }))
  } else {
    await user.click(screen.getByRole('switch', { name: storageModule }))
    await user.click(screen.getByRole('switch', { name: storageModule }))
  }
  await waitFor(() => expect(snapshot().storage.uploadFileSizeLimit).toBe(50 * 1024 * 1024))
  expect(snapshot().storage).toMatchObject({ backend: 'local', secretAccessKey: { action: '' }, forcePathStyle: false })
  await user.click(screen.getByRole('combobox', { name: 'Storage backend' }))
  await user.click(await screen.findByRole('option', { name: 'Cloudflare R2' }))
  expect(screen.getByLabelText('Upload limit (MiB)')).toHaveValue(50)
  expect(screen.getByLabelText('Upload limit (MiB)')).toHaveAttribute('aria-invalid', 'false')
  expect(snapshot().storage).toMatchObject({ backend: 'r2', region: 'auto', forcePathStyle: true })
})

it.each([
  ['smtp only', 'google'],
  ['smtp only', 'github'],
  ['all auth', 'google'],
  ['all auth', 'github'],
] as const)('clears only the intended credentials when turning off %s with %s configured', async (mode, provider) => {
  vi.stubGlobal('PointerEvent', MouseEvent)
  const initial = configuration()
  initial.auth.smtp = {
    enabled: true, host: 'smtp.example.test', port: 2525, username: 'fixture',
    passwordSet: true, password: { action: 'replace', value: 'fixture password' },
    senderName: 'Sender', senderEmail: 'sender@example.test',
  }
  initial.auth.oauth[provider] = {
    enabled: true, clientId: 'client', secretSet: true, secret: { action: 'replace', value: 'fixture oauth' }, fields: {},
  }
  initial.auth.anonymousSignIn = true
  const user = userEvent.setup()
  render(<IntegrationForm configuration={initial} />)
  const priorOAuth = snapshot().auth.oauth
  await user.click(screen.getByRole('switch', { name: mode === 'all auth' ? 'Authentication' : 'Custom SMTP' }))
  const { auth, services } = snapshot()
  expect(auth.smtp).toEqual({
    enabled: false, host: '', port: 587, username: '', passwordSet: false,
    password: { action: '' }, senderName: '', senderEmail: '',
  })
  const enabled = mode !== 'all auth'
  expect(services.auth).toBe(enabled)
  expect(auth.enabled).toBe(enabled)
  expect(auth.anonymousSignIn).toBe(enabled)
  expect(auth.oauth).toEqual(enabled ? priorOAuth : {})
})

it.each(['Google', 'GitHub'])('reopens the provider picker at its initial state after disabling Auth with %s available', async (provider) => {
  vi.stubGlobal('PointerEvent', MouseEvent)
  const user = userEvent.setup()
  render(<IntegrationForm configuration={configuration()} />)
  const auth = screen.getByRole('switch', { name: 'Authentication' })
  await user.click(screen.getByRole('button', { name: 'Add authentication provider' }))
  expect(await screen.findByRole('menuitem', { name: provider })).toBeVisible()
  fireEvent.click(auth)
  expect(screen.queryByRole('menuitem', { name: provider })).not.toBeInTheDocument()
  await user.click(auth)
  expect(screen.queryByRole('menuitem', { name: provider })).not.toBeInTheDocument()
  await user.click(screen.getByRole('button', { name: 'Add authentication provider' }))
  expect(await screen.findByRole('menuitem', { name: provider })).toBeVisible()
  expect(snapshot().auth.oauth).toEqual({})
})
