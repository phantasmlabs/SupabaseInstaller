export const bytesPerMiB = 1024 * 1024
export const maxUploadLimitMiB = 5120
export const uploadLimitError = `Upload limit must be an integer between 1 and ${maxUploadLimitMiB} MiB`

export function uploadLimitBytes(input: string): number {
  const mib = Number(input)
  return Number.isInteger(mib) && mib >= 1 && mib <= maxUploadLimitMiB
    ? mib * bytesPerMiB
    : Number.NaN
}
