import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import type { StorageConfig } from '../../../api/types'
import { StorageSection } from './StorageSection'

const configured = (): StorageConfig => ({
  backend: 'r2', bucket: 'usepulse', region: 'Asia-Pacific (APAC)',
  accountId: '0123456789abcdef0123456789abcdef', endpoint: '',
  accessKeyId: 'access', secretAccessKeySet: true, secretAccessKey: { action: 'retain' },
  forcePathStyle: true, s3CompatibleApi: false, uploadFileSizeLimit: 50 * 1024 * 1024, localPath: '',
})

it.each(['', 'apac', 'Asia-Pacific (APAC)', 'us-east-1'])('normalizes an existing R2 region %j without editing credentials', async (region) => {
  const onSave = vi.fn()
  render(<StorageSection initial={{ ...configured(), region }} revision={1} storageEnabled onSave={onSave} />)
  expect(screen.getByLabelText('Region')).toHaveValue('auto')
  expect(screen.getByLabelText('Region')).toHaveAttribute('readonly')
  expect(screen.getByRole('button', { name: 'Save Storage' })).toBeEnabled()
  await userEvent.setup().click(screen.getByRole('button', { name: 'Save Storage' }))
  await waitFor(() => expect(onSave).toHaveBeenCalledTimes(1))
  expect(onSave.mock.calls[0][0].value).toMatchObject({ region: 'auto', secretAccessKey: { action: 'retain' } })
  expect(onSave.mock.calls[0][0].dirty).toMatchObject({ region: true })
})

it.each(['eu-west-2', 'ap-southeast-1', 'us-east-1'])('keeps AWS S3 region %s editable', (region) => {
  render(<StorageSection initial={{ ...configured(), backend: 'aws-s3', accountId: '', region }} revision={1} storageEnabled onSave={vi.fn()} />)
  expect(screen.getByLabelText('Region')).toHaveValue(region)
  expect(screen.getByLabelText('Region')).not.toHaveAttribute('readonly')
})

it('normalizes legacy R2 path style and blocks invalid upload edits before saving', async () => {
  const onSave = vi.fn()
  const user = userEvent.setup()
  render(<StorageSection initial={{ ...configured(), region: 'auto', forcePathStyle: false }} revision={1} storageEnabled onSave={onSave} />)
  const input = screen.getByRole('spinbutton', { name: 'Upload limit (MiB)' })
  const save = screen.getByRole('button', { name: 'Save Storage' })
  expect(save).toBeEnabled()
  for (const invalid of ['', '0', '1.5', '5121']) {
    await user.clear(input)
    if (invalid) await user.type(input, invalid)
    expect(input).toHaveAttribute('aria-invalid', 'true')
    expect(save).toBeDisabled()
    await user.click(save)
    expect(onSave).not.toHaveBeenCalled()
  }
  await user.clear(input)
  await user.type(input, '5120')
  await user.click(save)
  await waitFor(() => expect(onSave).toHaveBeenCalledTimes(1))
  expect(onSave.mock.calls[0][0].value).toMatchObject({ forcePathStyle: true, uploadFileSizeLimit: 5120 * 1024 * 1024 })
})
