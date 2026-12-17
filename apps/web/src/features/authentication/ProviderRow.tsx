import { ChevronRight, CircleCheck, KeyRound, Mail, Smartphone } from 'lucide-react'

export function ProviderRow({ item, label, enabled, error, onClick }: { item: string; label: string; enabled?: boolean; error?: boolean; onClick: () => void }) {
  const Icon = item === 'email' ? Mail : item === 'phone' ? Smartphone : KeyRound
  return <button type="button" className="auth-provider-row" data-density="dashboard-compact-row" onClick={onClick}>
    <span className="auth-provider-name"><Icon aria-hidden="true" />{label}</span>
    <span className="auth-provider-action"><span className={enabled ? 'auth-provider-status is-enabled' : 'auth-provider-status'}>{enabled && <CircleCheck aria-hidden="true" />}{error ? 'Retry' : enabled === undefined ? 'Loading…' : enabled ? 'Enabled' : 'Disabled'}</span><ChevronRight aria-hidden="true" /></span>
  </button>
}
