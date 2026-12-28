import { saveRuntime } from '../../ha/runtimeConfiguration'
import { useMutation } from '@tanstack/react-query'
import { useQueryClient } from '@tanstack/react-query'
import { APIError, apiFetch } from '../../../api/client'
import type { UpdateSecretInput } from '../../../api/types'
import { sectionEndpoint, type ConfigurationSection, type PendingConfigurationSave } from './types'

export type ConfigurationOperation = { projectId: string; operationId: string; revision?: number }

function normalizeSecrets(value: unknown): unknown {
  if (Array.isArray(value)) return value.map(normalizeSecrets)
  if (!value || typeof value !== 'object') return value
  const output: Record<string, unknown> = {}
  for (const [key, child] of Object.entries(value)) {
    if (key === 'value' && typeof (value as { action?: unknown }).action === 'string' && (value as { action: string }).action !== 'replace') continue
    output[key] = normalizeSecrets(child)
  }
  // Redacted responses carry a configured marker but intentionally omit the
  // command. At the update boundary that marker means retain unless the user
  // chose replace/remove in the section form.
  for (const [setKey, secretKey] of [['passwordSet', 'password'], ['secretSet', 'secret'], ['secretAccessKeySet', 'secretAccessKey'], ['valueSet', 'value']] as const) {
    const secret = output[secretKey]
    if (output[setKey] === true && secret && typeof secret === 'object' && (secret as { action?: unknown }).action === '') output[secretKey] = { action: 'retain' }
  }
  return output
}

// The normalizer already copies every container in the JSON-shaped payload.
export function normalizeConfigurationValue(value: unknown) { return normalizeSecrets(value) }

export function useConfigurationMutation(projectId: string, _revision: number, onQueued: (result: ConfigurationOperation) => void, onError?: (error: Error) => void) {
  const queryClient = useQueryClient()
  return useMutation({
    mutationFn: (pending: PendingConfigurationSave) => {
      if (pending.migrateTwitterRevision !== undefined) {
        if (projectId.startsWith('ha.') || pending.section !== 'oauth' || pending.provider !== 'x') throw new Error('Unsupported X configuration change')
        return apiFetch<ConfigurationOperation>(`/api/projects/${encodeURIComponent(projectId)}/configuration/oauth/x/migrate-twitter`, {
          method: 'POST', body: JSON.stringify({ expectedRevision: pending.migrateTwitterRevision }),
        })
      }
      if (projectId.startsWith('ha.k3s-')) return saveRuntime(projectId,_revision,pending)
      const endpoint = sectionEndpoint(pending.section, pending.provider)
      return apiFetch<ConfigurationOperation>(`/api/projects/${projectId}/configuration/${endpoint}`, { method: 'PATCH', body: JSON.stringify({ value: normalizeConfigurationValue(pending.value) }) })
    },
    onSuccess: async (result) => {
      const refresh = queryClient.invalidateQueries({ queryKey: ['project-configuration', projectId] })
      if (!result.operationId) await refresh
      onQueued(result)
      void queryClient.invalidateQueries({ queryKey: ['project', projectId] })
    },
    onError: (error, pending) => {
      if (error instanceof APIError && error.fields && pending.setError) for (const [path, message] of Object.entries(error.fields)) pending.setError(stripFieldPath(pending, path), message)
      onError?.(error instanceof Error ? error : new Error('Configuration update failed'))
    },
  })
}

function stripFieldPath(pending: PendingConfigurationSave, path: string) {
  if (pending.section === 'captcha') return path.replace(/^auth\.captcha\./, '')
  const prefixes = pending.section === 'oauth' && pending.provider
    ? [`auth.oauth.${pending.provider}.`, `oauth.${pending.provider}.`]
    : pending.section === 'smtp' ? ['auth.smtp.', 'smtp.'] : [`${pending.section}.`]
  return prefixes.find((prefix) => path.startsWith(prefix)) ? path.slice(prefixes.find((prefix) => path.startsWith(prefix))!.length) : path
}

export type { UpdateSecretInput }
