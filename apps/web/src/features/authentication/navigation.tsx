import { loadCaptcha } from '@/app/projectTabs'
import { WorkspaceNavigation } from '@/components/app/WorkspaceNavigation'

const authenticationGroups = [
  { label: 'Notifications', items: [['emails', 'Emails']] },
  { label: 'Configuration', items: [
    ['sign-in-providers', 'Sign In / Providers'],
    ['rate-limits', 'Rate Limits'],
    ['multi-factor', 'Multi-Factor'],
    ['url-configuration', 'URL Configuration'],
    ['captcha', 'CAPTCHA', loadCaptcha],
  ] },
] as const

export function AuthenticationNavigation() {
  return <WorkspaceNavigation section="authentication" groups={authenticationGroups} />
}
