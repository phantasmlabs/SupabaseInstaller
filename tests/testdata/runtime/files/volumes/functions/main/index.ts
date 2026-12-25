// Worker transformation fixture. No request handler.
const memoryLimitMb = 150
const workerTimeoutMs = 1 * 60 * 1000
export async function isValidHybridJWT() { return false }
export const worker = () => EdgeRuntime.userWorkers.create({ memoryLimitMb, workerTimeoutMs })
