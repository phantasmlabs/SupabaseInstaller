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

it('lets an existing R2 location hint be corrected without editing credentials', async () => {
  const onSave = vi.fn()
  render(<StorageSection initial={configured()} revision={1} storageEnabled onSave={onSave} />)
  expect(screen.getByLabelText('Region')).toHaveValue('auto')
  expect(screen.getByLabelText('Region')).toHaveAttribute('readonly')
  expect(screen.getByRole('button', { name: 'Save Storage' })).toBeEnabled()
  await userEvent.setup().click(screen.getByRole('button', { name: 'Save Storage' }))
  await waitFor(() => expect(onSave).toHaveBeenCalledTimes(1))
  expect(onSave.mock.calls[0][0].value).toMatchObject({ region: 'auto', secretAccessKey: { action: 'retain' } })
  expect(onSave.mock.calls[0][0].dirty).toMatchObject({ region: true })
})

it('keeps AWS S3 regions editable', () => {
  render(<StorageSection initial={{ ...configured(), backend: 'aws-s3', accountId: '', region: 'ap-southeast-1' }} revision={1} storageEnabled onSave={vi.fn()} />)
  expect(screen.getByLabelText('Region')).toHaveValue('ap-southeast-1')
  expect(screen.getByLabelText('Region')).not.toHaveAttribute('readonly')
})
