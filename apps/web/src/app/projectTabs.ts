import type { SessionResponse } from '@/api/session'

// Older Managers don't declare projectCommands. Preserve their existing tabs.
export function hasBackupTab(id: string, session?: SessionResponse) {
  if (/^ha\.(monitor|recovery)-/.test(id)) return false
  if (!id.startsWith('ha.k3s-')) return true
  return session?.k3sSocial?.id === id && session.projectCommands !== false
}

// Keep navigation and the code loaded on pointer/keyboard intent in sync.
// These imports do not prefetch API data, credentials, or Worker permissions.
export const loadClusterProject = () => import('../features/ha/HAClustersPage')
export const loadFunctions = () => import('../features/project/FunctionsPage')
export const loadSecrets = () => import('../features/project/FunctionSecretsPage')
export const loadCaptcha = () => import('../features/authentication/CaptchaPage')
export const loadLogs = () => import('../features/project/FunctionLogsPage')

// Warming code must never block a link or turn a failed import into an
// unhandled rejection. Route navigation still owns loading and errors.
export function warmOnIntent(load?: () => Promise<unknown>) {
  if (!load) return
  const warm = () => { void load().catch(() => undefined) }
  return {onPointerEnter: warm, onFocus: warm}
}

export const projectTabs = [
  { path: 'overview', label: 'Project Overview', load: () => import('../features/project/OverviewPage') },
  { path: 'authentication', label: 'Authentication', load: () => import('../features/authentication/AuthenticationWorkspace') },
  { path: 'functions', label: 'Edge Functions', load: () => Promise.all([
    import('../features/project/FunctionsWorkspace'), loadFunctions(),
  ]) },
  { path: 'backups', label: 'Backups', load: () => import('../features/project/BackupsPage') },
  { path: 'infrastructure', label: 'Infrastructure', load: loadClusterProject },
  { path: 'configuration', label: 'Project Settings', load: () => import('../features/project/configuration/ConfigurationPage') },
] as const

export function projectSection(relativePath: string) {
  const [section, child] = relativePath.toLowerCase().replace(/\/+$/, '').split('/').slice(1)
  if (!section) return 'overview'
  if (child && section !== 'authentication' && section !== 'functions') return undefined
  return projectTabs.find(tab => tab.path === section)?.path
}
