import { bytesPerMiB, maxUploadLimitMiB, uploadLimitBytes } from './uploadLimit'
import { storageSchema } from './schema'
import { defaultConfiguration, projectConfigurationSchema } from '../../projects/projectSchema'

it('round trips every allowed whole MiB through create and update storage schemas', () => {
  const initial = defaultConfiguration().storage
  const createStorage = projectConfigurationSchema.shape.storage
  for (let mib = 1; mib <= maxUploadLimitMiB; mib++) {
    const bytes = uploadLimitBytes(String(mib))
    if (bytes / bytesPerMiB !== mib ||
      !createStorage.safeParse({ ...initial, uploadFileSizeLimit: bytes }).success ||
      !storageSchema.safeParse({ ...initial, uploadFileSizeLimit: bytes }).success) {
      throw new Error(`Schemas disagree on ${mib} MiB`)
    }
  }

  for (const invalid of ['', ' ', '0', '-1', '1.5', '5120.1', '5121', 'NaN', 'Infinity']) {
    const bytes = uploadLimitBytes(invalid)
    expect(bytes, invalid).toBeNaN()
    expect(createStorage.safeParse({ ...initial, uploadFileSizeLimit: bytes }).success).toBe(false)
    expect(storageSchema.safeParse({ ...initial, uploadFileSizeLimit: bytes }).success).toBe(false)
  }
})
