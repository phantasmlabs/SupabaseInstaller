// @vitest-environment node
import type { UseFormReturn } from 'react-hook-form'
import type { Services } from '@/api/types'
import { serviceControlState, setServiceEnabled } from '../../projects/PresetStep'
import { defaultConfiguration, type ProjectForm } from '../../projects/projectSchema'
import { servicesSchema } from './schema'
import { changeServices } from './ServicesSection'

const keys = [
  'database', 'gateway', 'auth', 'rest', 'studio', 'postgresMeta', 'realtime',
  'storage', 'imgproxy', 'functions', 'supavisor', 'logs', 'vector', 'directDb',
] as const satisfies readonly (keyof Services)[]

function closed(services: Services) {
  const exposesAPI = services.auth || services.rest || services.studio ||
    services.realtime || services.storage || services.functions
  return services.database &&
    (services.gateway || !exposesAPI) &&
    (services.postgresMeta || !services.studio) &&
    (services.rest || !services.storage) &&
    (services.storage || !services.imgproxy) &&
    services.logs === services.vector
}

it('exhaustively checks service validation and closure under every enabled toggle', () => {
  const defaults = defaultConfiguration()
  expect([...keys].sort()).toEqual(Object.keys(defaults.services).sort())
  let states = 0
  let settingsTransitions = 0
  let wizardTransitions = 0
  for (let mask = 0; mask < 2 ** keys.length; mask++) {
    const initial = Object.fromEntries(keys.map((key, bit) => [key, Boolean(mask & (1 << bit))])) as unknown as Services
    const valid = closed(initial)
    if (servicesSchema.safeParse(initial).success !== valid) {
      throw new Error(`Unexpected validation for ${JSON.stringify(initial)}`)
    }
    if (!valid) continue
    states++
    for (const key of keys) {
      const enabled = !initial[key]
      if (key !== 'database') {
        settingsTransitions++
        if (!closed(changeServices(initial, key, enabled))) {
          throw new Error(`Settings counterexample at ${key}=${enabled} from ${JSON.stringify(initial)}`)
        }
      }
      if (serviceControlState(initial, 'external', key).forced) continue
      wizardTransitions++
      let result = initial
      const form = {
        getValues: (path: string) => path === 'configuration.services' ? initial
          : path === 'configuration.auth' ? defaults.auth : defaults.storage,
        setValue: (path: string, value: unknown) => {
          if (path === 'configuration.services') result = value as Services
        },
      } as unknown as UseFormReturn<ProjectForm>
      setServiceEnabled(form, key, enabled)
      if (!closed(result)) {
        throw new Error(`Wizard counterexample at ${key}=${enabled} from ${JSON.stringify(initial)}`)
      }
    }
  }
  expect(states).toBe(784)
  expect(settingsTransitions).toBe(10_192)
  expect(wizardTransitions).toBe(8_408)
})
