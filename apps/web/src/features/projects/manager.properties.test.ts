import { validSlug } from '../ha/useServers'
import { normalizeConfigurationValue } from '../project/configuration/useConfigurationMutation'
import { normalizeCreateConfiguration, projectSlugSchema, slugify, type ProjectConfigurationForm } from './projectSchema'

it('maps every tested nonempty slug to a valid fixed point, including a separator at the length limit', () => {
  for (const n of [0, 1, 2, 61, 62, 63, 64, 256]) {
    for (const separator of ['-', '.', '  ', '🙂', '/', '中文', '_', '']) {
      for (const tail of ['', 'B', '12', '-XY--']) {
        const input = 'A'.repeat(n)+separator+tail
        const slug = slugify(input)
        expect(slugify(slug),input).toBe(slug)
        expect(projectSlugSchema.safeParse(slug).success,input).toBe(slug !== '')
        expect(projectSlugSchema.safeParse(input).success,input).toBe(input !== '' && input === slug)
        expect(validSlug(input), input).toBe(projectSlugSchema.safeParse(input).success)
        expect(validSlug(slug), slug).toBe(slug !== '')
      }
    }
  }
})

it('never submits leftover field values for non-replacement commands at any tested nesting depth', () => {
  for (const key of ['password','secret','secretAccessKey','value']) {
    for (const action of ['', 'retain', 'remove', 'replace']) {
      for (const set of [false, true]) {
        const field = {action, value:'test-input'}
        const record = {[key+'Set']:set, [key]:field}
        for (const input of [record, [record], {auth:{smtp:record}}, {providers:[{fields:[record]}]}]) {
          const original = JSON.stringify(input)
          const patch = normalizeConfigurationValue(input)
          const create = normalizeCreateConfiguration(input as unknown as ProjectConfigurationForm)
          for (const result of [patch, create]) {
            expect(JSON.stringify(result).includes(field.value)).toBe(action === 'replace')
          }
          expect(normalizeConfigurationValue(patch)).toEqual(patch)
          expect(normalizeCreateConfiguration(create as unknown as ProjectConfigurationForm)).toEqual(create)
          expect(JSON.stringify(input)).toBe(original)
        }
        const command = set && !action ? 'retain' : action
        expect(normalizeConfigurationValue(record)).toMatchObject({[key]:{action:command}})
      }
    }
  }
})

it('shares the same raw slug contract for inventory and wizard validation', () => {
  for (const raw of [null, undefined, 123, [], {}, 'a--b', 'a-', '-a', 'u'.repeat(63), 'u'.repeat(64), 'a/b']) {
    expect(validSlug(raw)).toBe(projectSlugSchema.safeParse(raw).success)
  }
})
