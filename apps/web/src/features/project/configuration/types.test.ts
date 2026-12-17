import { describe, expect, it } from 'vitest'
import type { RedactedProjectConfiguration, Services } from '../../../api/types'
import { normalizeRedactedConfiguration, sectionImpact, affectedServices } from './types'
import { normalizeConfigurationValue } from './useConfigurationMutation'
import { storageSchema, smtpSchema, oauthProviderSchema, authSchema, functionsSchema } from './schema'
import { defaultConfiguration } from '../../projects/projectSchema'

function omittedConfiguration(): RedactedProjectConfiguration {
  return {
    revision: 7,
    general: { domain: 'bee.example.com', siteUrl: 'https://example.com', supabaseVersion: 'self-hosted/v0.8.0' },
    services: { database: true, gateway: true, auth: true, rest: true, studio: true, postgresMeta: true, realtime: false, storage: false, imgproxy: false, functions: false, supavisor: false, logs: false, vector: false, directDb: false },
    auth: {
      enabled: true, jwtExpiry: 3600, disableSignup: false,
      email: { enabled: true, allowSignup: true, confirmEmail: false, secureEmailChange: false, doubleConfirmChanges: false },
      phone: { enabled: false, secretSet: false, secret: { action: '' } },
      anonymousSignIn: false, smtp: { enabled: false, host: '', port: 0, username: '', passwordSet: false, password: { action: '' }, senderEmail: '', senderName: '' }, rateLimits: { emailSent: 30, smsSent: 30, tokenRefresh: 150, tokenVerification: 30, anonymousUsers: 30, signupsAndSignins: 30 }, mfa: { totpEnrollEnabled: true, totpVerifyEnabled: true, phoneEnrollEnabled: false, phoneVerifyEnabled: false, maxEnrolledFactors: 10, phoneOtpLength: 6 },
      mailer: defaultConfiguration().auth.mailer,
      oauth: { google: { enabled: false, clientId: '', secretSet: false, secret: { action: '' } } },
    },
    storage: { backend: 'local', s3CompatibleApi: false, bucket: '', region: '', endpoint: '', accountId: '', accessKeyId: '', secretAccessKeySet: false, secretAccessKey: { action: '' }, forcePathStyle: false, uploadFileSizeLimit: 50 * 1024 * 1024, localPath: '/data' },
    realtime: { maxConnections: 100, databasePoolSize: 5, logLevel: 'info' },
    functions: { defaultJwtVerification: true, variables: [] },
    database: { version: '17', directPort: false, directPortNumber: 0, maxConnections: 100, sharedBuffers: '128MB' },
    pooler: { transactionPort: 6543, sessionPort: 5432, poolSize: 20, maxClientConnections: 100 },
    network: { gateway: 'envoy', httpsMode: 'external', apiPort: 8000, studioPort: 3000, directDatabasePort: 5432, poolerPort: 6543 },
  }
}

describe('configuration projection normalization', () => {
  it('keeps GoTrue rate-limit and MFA settings in defaults and Auth schema parsing', () => {
    const auth = defaultConfiguration().auth
    expect(auth.rateLimits).toEqual({ emailSent: 30, smsSent: 30, tokenRefresh: 150, tokenVerification: 30, anonymousUsers: 30, signupsAndSignins: 30 })
    expect(auth.mfa).toEqual({ totpEnrollEnabled: true, totpVerifyEnabled: true, phoneEnrollEnabled: false, phoneVerifyEnabled: false, maxEnrolledFactors: 10, phoneOtpLength: 6 })
    expect(authSchema.safeParse(auth).success).toBe(true)
  })

  it('fills omitted phone provider and OAuth fields with schema-valid values', () => {
    const config = normalizeRedactedConfiguration(omittedConfiguration())
    expect(config.auth.phone.provider).toBe('')
    expect(config.auth.phone.fields).toEqual({})
    expect(config.auth.oauth?.google.fields).toEqual({})
    expect(config.functions.variables).toEqual([])
    expect(config.database.extensions).toEqual([])
  })

  it('hydrates legacy missing auth site and internal database pool defaults', () => {
    const config = normalizeRedactedConfiguration(omittedConfiguration())
    expect(config.general.authSiteUrl).toBe('')
    expect(config.pooler.internalDbPoolSize).toBe(5)
  })

  it('reads legacy Caddy snapshots so Network UI can offer external migration', () => {
    const legacy = omittedConfiguration()
    legacy.network.httpsMode = 'caddy'
    const config = normalizeRedactedConfiguration(legacy)
    expect(config.network.httpsMode).toBe('caddy')
  })

  it('labels rendered configuration changes as recreate', () => {
    expect(sectionImpact('smtp', {})).toBe('recreate')
    expect(sectionImpact('oauth', {})).toBe('recreate')
    expect(sectionImpact('auth', {})).toBe('recreate')
    expect(sectionImpact('storage', {})).toBe('recreate')
    expect(sectionImpact('realtime', {})).toBe('recreate')
    expect(sectionImpact('functions', {})).toBe('recreate')
  })

  it('calculates general changes including Auth, Studio, and gateway', () => {
    expect(affectedServices('general', { domain: 'new.example.com' })).toEqual(['Gateway', 'Auth', 'Studio'])
  })

  it('matches Manager truth tables for enabled configured secrets and endpoints', () => {
    const storage = { backend: 's3' as const, s3CompatibleApi: true, bucket: 'bucket', region: 'us-east-1', endpoint: 'not-a-url', accountId: '', accessKeyId: 'key', secretAccessKeySet: true, secretAccessKey: { action: 'remove' as const }, forcePathStyle: false, localPath: '' }
    expect(storageSchema.safeParse(storage).success).toBe(false)
    const smtp = { enabled: true, host: 'smtp.example.com', port: 587, username: 'u', passwordSet: true, password: { action: 'remove' as const }, senderEmail: 'a@example.com', senderName: 'A' }
    expect(smtpSchema.safeParse(smtp).success).toBe(false)
    const oauth = { enabled: true, clientId: 'client', secretSet: true, secret: { action: 'remove' as const }, fields: {} }
    expect(oauthProviderSchema('google').safeParse(oauth).success).toBe(false)
    const phone = { enabled: true, provider: 'twilio', secretSet: true, secret: { action: 'remove' as const }, fields: { accountSid: 'a', messageServiceSid: 'm' } }
    const auth = { ...defaultConfiguration().auth, email: { ...defaultConfiguration().auth.email, confirmEmail: false }, phone, smtp: { ...smtp, password: { action: 'retain' as const } } }
    expect(authSchema.safeParse(auth).success).toBe(false)
    expect(functionsSchema.safeParse({ defaultJwtVerification: true, variables: [{ name: 'SUPABASE_URL', valueSet: false, value: { action: '' } }] }).success).toBe(false)
  })

  it('accepts redacted configured function values and sends retain at update boundary', () => {
    const initial = { defaultJwtVerification: true, variables: [{ name: 'OPENAI_API_KEY', valueSet: true, value: { action: '' as const } }] }
    expect(functionsSchema.safeParse(initial).success).toBe(true)
    expect(normalizeConfigurationValue(initial)).toEqual({ defaultJwtVerification: true, variables: [{ name: 'OPENAI_API_KEY', valueSet: true, value: { action: 'retain' } }] })
  })

  it('distinguishes service disable from removing a secret on an already disabled section', () => {
    const services = { auth: true } as import('../../../api/types').Services
    expect(sectionImpact('smtp', { enabled: false }, services, { enabled: true })).toBe('recreate')
    expect(sectionImpact('smtp', { enabled: false }, services, { enabled: false })).toBe('none')
  })

  it('does not request runtime work when a general owner is disabled', () => {
    const disabled = { gateway: false, auth: false, studio: false } as Services
    expect(affectedServices('general', { domain: true }, undefined, disabled)).toEqual([])
    expect(sectionImpact('general', { domain: 'new.example.com' }, disabled)).toBe('none')
  })

  it('does not request runtime work when Network owner is disabled', () => {
    const disabled = { gateway: false } as Services
    expect(affectedServices('network', { gateway: true }, undefined, disabled)).toEqual([])
    expect(sectionImpact('network', { gateway: 'envoy' }, disabled)).toBe('none')
  })

  it('does not request runtime work when Pooler owner is disabled', () => {
    const disabled = { supavisor: false } as Services
    expect(affectedServices('pooler', { poolSize: true }, undefined, disabled)).toEqual([])
    expect(sectionImpact('pooler', { poolSize: 20 }, disabled)).toBe('none')
  })
})

it('normalizes every combination of omitted legacy fields without mutating the snapshot', () => {
  const full = omittedConfiguration()
  full.general.authSiteUrl = 'https://login.example.com'
  full.auth.redirectUrls = ['https://app.example.com/ready']
  full.auth.phone.provider = 'messagebird'
  full.auth.phone.fields = { originator: 'Origin' }
  full.auth.oauth!.google.fields = { skipNonceChecks: 'true' }
  full.database.extensions = ['vector']
  full.pooler.internalDbPoolSize = 9
  const fields = [
    ['general', 'authSiteUrl'], ['auth', 'redirectUrls'], ['auth', 'phone', 'provider'],
    ['auth', 'phone', 'fields'], ['auth', 'oauth', 'google', 'fields'],
    ['database', 'extensions'], ['pooler', 'internalDbPoolSize'],
  ] as const
  for (let mask = 0; mask < 2 ** fields.length; mask++) {
    const snapshot = structuredClone(full)
    const expected = structuredClone(full)
    const fallback = ['', [], '', {}, {}, [], 5]
    fields.forEach((path, bit) => {
      if (!(mask & (1 << bit))) return
      const parentOf = (object: object) => path.slice(0, -1).reduce(
        (parent, key) => parent[key] as Record<string, unknown>, object as Record<string, unknown>,
      )
      const field = path[path.length - 1]
      delete parentOf(snapshot)[field]
      parentOf(expected)[field] = fallback[bit]
    })
    const before = structuredClone(snapshot)
    const normalized = normalizeRedactedConfiguration(snapshot)
    expect(normalized).toEqual(expected)
    expect(normalizeRedactedConfiguration(normalized)).toEqual(normalized)
    expect(snapshot).toEqual(before)
  }
})

it('retains configured redacted markers and strips stale plaintext from every non-replace action', () => {
  const slots = [
    ['passwordSet', 'password'], ['secretSet', 'secret'],
    ['secretAccessKeySet', 'secretAccessKey'], ['valueSet', 'value'],
  ] as const
  for (const [presence, slot] of slots) {
    for (const configured of [false, true]) {
      for (const action of ['', 'retain', 'remove', 'replace']) {
        for (const value of ['', ' spaces ', '钥匙🔥\nsecond line']) {
          const input = [{ wrapper: { [presence]: configured, [slot]: { action, value } } }]
          const expectedAction = !action && configured ? 'retain' : action
          const command = action === 'replace' ? { action, value } : { action: expectedAction }
          const normalized = normalizeConfigurationValue(input)
          expect(normalized).toEqual([{ wrapper: { [presence]: configured, [slot]: command } }])
          expect(normalizeConfigurationValue(normalized)).toEqual(normalized)
          expect(input[0].wrapper[slot]).toEqual({ action, value })
        }
      }
    }
  }
})

it('previews runtime changes only for enabled service owners', () => {
  const cases = [
    ['general', ['gateway', 'auth', 'studio'], ['Gateway', 'Auth', 'Studio']],
    ['network', ['gateway'], ['Gateway']],
    ['pooler', ['supavisor'], ['Supavisor']],
    ['smtp', ['auth'], ['Auth']],
    ['oauth', ['auth'], ['Auth']],
    ['storage', ['storage'], ['Storage']],
    ['realtime', ['realtime'], ['Realtime']],
    ['functions', ['functions'], ['Edge Functions']],
  ] as const
  for (const [section, owners, labels] of cases) {
    for (let mask = 0; mask < 2 ** owners.length; mask++) {
      const services = Object.fromEntries(owners.map((owner, bit) => [owner, Boolean(mask & (1 << bit))])) as unknown as Services
      const expected = labels.filter((_, bit) => Boolean(mask & (1 << bit)))
      expect(affectedServices(section, { setting: true }, {}, services)).toEqual(expected)
      expect(sectionImpact(section, { setting: true }, services)).toBe(expected.length ? 'recreate' : 'none')
    }
  }
  for (const section of ['auth', 'smtp', 'oauth'] as const) {
    for (const wasEnabled of [false, true]) {
      expect(sectionImpact(section, { enabled: false }, { auth: true } as Services, { enabled: wasEnabled }))
        .toBe(wasEnabled ? 'recreate' : 'none')
    }
  }
})

it('accepts configured update secrets only where edit intent and service state allow them', () => {
  for (const enabled of [false, true]) {
    for (const secretSet of [false, true]) {
      for (const command of [{ action: '' }, { action: 'retain' }, { action: 'remove' }, { action: 'replace', value: 'fixture' }] as const) {
        const allowed = !enabled || (secretSet ? command.action !== 'remove' : command.action === 'replace')
        const smtp = {
          enabled, host: 'smtp.example.test', port: 587, username: 'sender',
          passwordSet: secretSet, password: command, senderEmail: 'sender@example.test', senderName: 'Sender',
        }
        const oauth = { enabled, clientId: 'fixture', secretSet, secret: command, fields: {} }
        const phone = { enabled, provider: 'twilio', secretSet, secret: command, fields: { accountSid: 'account', messageServiceSid: 'service' } }
        const auth = { ...defaultConfiguration().auth, phone }
        expect(smtpSchema.safeParse(smtp).success).toBe(allowed)
        expect(oauthProviderSchema('google').safeParse(oauth).success).toBe(allowed)
        expect(authSchema.safeParse(auth).success).toBe(allowed)
      }
    }
  }
})

it('isolates mutable request containers without altering frozen form data', () => {
  for (const configured of [true, false]) {
    for (const action of ['', 'retain', 'replace', 'remove']) {
      const command = Object.freeze({ action, value: 'fixture' })
      const storage = Object.freeze({ secretAccessKeySet: configured, secretAccessKey: command })
      const input = Object.freeze({ patches: Object.freeze([storage, null]) })
      const output = normalizeConfigurationValue(input) as { patches: Array<{ secretAccessKeySet: boolean; secretAccessKey: { action: string; value?: string } } | null> }
      expect(output).not.toBe(input)
      expect(output.patches).not.toBe(input.patches)
      expect(output.patches[0]).not.toBe(storage)
      expect(output.patches[0]?.secretAccessKey).not.toBe(command)
      expect(output.patches[1]).toBeNull()
      output.patches[0]!.secretAccessKey.action = 'replace'
      output.patches.push(null)
      expect(command).toEqual({ action, value: 'fixture' })
      expect(input.patches).toHaveLength(2)
    }
  }
})
