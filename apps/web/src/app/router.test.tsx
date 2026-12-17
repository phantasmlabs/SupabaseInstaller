import { StudioRedirect } from '../features/project/StudioLink'
import { isValidElement } from 'react'
import { matchRoutes, Navigate } from 'react-router-dom'
import {
  EmailsRoute,
  EmailTemplateEditorRoute,
  MultiFactorRoute,
  RateLimitsRoute,
  RetainedAuthenticationRedirect,
  SignInProvidersRoute,
  URLConfigurationRoute,
} from '../features/authentication/AuthenticationWorkspace'
import { ConfigurationPage } from '../features/project/configuration/ConfigurationPage'

import { BackupsPage } from '../features/project/BackupsPage'
import { FunctionLogsPage } from '../features/project/FunctionLogsPage'
import { FunctionsPage } from '../features/project/FunctionsPage'
import { FunctionSecretsPage } from '../features/project/FunctionSecretsPage'
import { createAppRouter, NotFoundPage } from './router'

const activeRoutes = [
  ['backups', BackupsPage],
  ['storage', StudioRedirect],
  ['configuration', ConfigurationPage],
  ['functions', FunctionsPage],
  ['functions/secrets', FunctionSecretsPage],
  ['functions/demo/logs', FunctionLogsPage],
  ['authentication/users', StudioRedirect],
  ['authentication/oauth-apps', RetainedAuthenticationRedirect],
  ['authentication/sign-in-providers', SignInProvidersRoute],
  ['authentication/emails', EmailsRoute],
  ['authentication/emails/invite', EmailTemplateEditorRoute],
  ['authentication/rate-limits', RateLimitsRoute],
  ['authentication/multi-factor', MultiFactorRoute],
  ['authentication/url-configuration', URLConfigurationRoute],
] as const

it('resolves project subroutes to the same pages for each project identity', async () => {
  const router = createAppRouter()
  try {
    for (const projectId of ['bee', 'pine-tree', '123', 'project%20one']) {
      for (const [path, component] of activeRoutes) {
        const route = matchRoutes(router.routes, `/projects/${projectId}/${path}`)?.at(-1)?.route
        expect(typeof route?.lazy, path).toBe('function')
        if (typeof route?.lazy === 'function') {
          expect(await route.lazy(), path).toMatchObject({ Component: component })
        }
      }
    }
  } finally {
    router.dispose()
  }
})

it('redirects the authentication index to emails and rejects removed project routes individually', () => {
  const router = createAppRouter()
  try {
    const removedPaths = [
      'services', 'database', 'realtime', 'pooler', 'network', 'secrets', 'settings',
      ...['policies', 'passkeys', 'oauth-server', 'sessions', 'attack-protection', 'auth-hooks', 'audit-logs', 'performance']
        .map((path) => `authentication/${path}`),
    ]
    for (const projectId of ['bee', 'pine-tree', '123', 'project%20one']) {
      const root = `/projects/${projectId}`
      const index = matchRoutes(router.routes, `${root}/authentication`)?.at(-1)?.route.element
      expect(isValidElement<{ to: string }>(index) && index.type === Navigate && index.props.to).toBe('emails')
      for (const path of removedPaths) {
        const fallback = matchRoutes(router.routes, `${root}/${path}`)?.at(-1)?.route.element
        expect(isValidElement(fallback) && fallback.type, path).toBe(NotFoundPage)
      }
    }
  } finally {
    router.dispose()
  }
})
