import type { MailerConfig } from '../../api/types'
import { defaultMailerConfiguration } from '../projects/projectSchema'

type LegacyMailer = {
  templates?: Partial<MailerConfig['templates']>
  notifications?: Partial<{
    [Key in keyof MailerConfig['notifications']]: Partial<MailerConfig['notifications'][Key]>
  }>
}

export function resolveMailer(config?: LegacyMailer): MailerConfig {
  const defaults = defaultMailerConfiguration()
  const notifications = defaults.notifications
  for (const key of Object.keys(notifications) as Array<keyof typeof notifications>) {
    const stored = config?.notifications?.[key]
    notifications[key] = {
      enabled: stored?.enabled ?? notifications[key].enabled,
      template: stored?.template ?? notifications[key].template,
    }
  }
  return {
    templates: { ...defaults.templates, ...config?.templates },
    notifications,
  }
}
