import { sessionView, type SessionResponse } from './session'

// A credential rotation must not reset navigation. A new session, account,
// role or capability must partition the UI even with the same username.
it('partitions every supported session capability independently of CSRF rotation', () => {
  const seen = new Set<string>()
  for (const role of ['admin', 'viewer', 'auditor', 'recovery', 'enrollment'] as const) {
    for (const username of ['test', 'test / 用户']) {
      for (const viewId of ['a', 'b']) {
        for (let flags = 0; flags < 8; flags++) {
          const base: SessionResponse = {
            username, role, viewId, mfa: !!(flags & 1), remoteNodes: !!(flags & 2),
            mustChangePassword: !!(flags & 4), csrfToken: 'initial-token',
          }
          const key = sessionView(base)
          expect(key).toBe(sessionView({ ...base, csrfToken: 'rotated-token' }))
          expect(key).not.toContain('initial-token')
          expect(seen.has(key)).toBe(false)
          seen.add(key)
        }
      }
    }
  }
  expect(seen.size).toBe(160)
})
