import { transferableAbortController } from 'node:util'
import '@testing-library/jest-dom/vitest'

// jsdom's signal and Node's fetch Request use separate implementations.
const nativeAbort = transferableAbortController()
Object.assign(globalThis, {
  AbortController: nativeAbort.constructor,
  AbortSignal: nativeAbort.signal.constructor,
})

afterEach(() => {
  vi.unstubAllGlobals()
})
