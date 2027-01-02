import type { ReactNode } from 'react'
import { CopyButton } from '@/components/app/CopyButton'
import { useLocation } from 'react-router-dom'
type Section = 'overview' | 'infrastructure' | 'settings'

export function ClusterWorkspace({ name, detail, panels, notice, actions, origin }: {
  origin?: string
  name: string
  detail: ReactNode
  panels: Partial<Record<Section, ReactNode>>
  notice?: ReactNode
  actions?: ReactNode
}) {
  const pathname = useLocation().pathname.toLowerCase().replace(/\/+$/, '')
  const active = pathname.endsWith('/configuration') ? 'settings' : pathname.endsWith('/infrastructure') ? 'infrastructure' : 'overview'
  return <main className="page project-overview-page cluster-workspace" data-density="dashboard">
    <header className="project-overview-header">
      <div><h1>{name}</h1>
        <div className="project-overview-origin">
          {origin ? <><span>{origin}</span><CopyButton value={origin} label="Project URL" /></> : detail}
        </div>
        {origin && detail}
      </div>
      {actions}
    </header>
    {notice}
    <div className="cluster-panel space-y-5" key={active}>
      {panels[active] || <p>Waiting for a verified project connection.</p>}
    </div>
  </main>
}

export function Facts({ title, rows }: { title: string; rows: [string, ReactNode][] }) {
  return <section className="cluster-block"><h2>{title}</h2>
    <dl>{rows.map(([key, value]) => <div key={key}><dt>{key}</dt><dd>{value}</dd></div>)}</dl>
  </section>
}

export function MetricStrip({ items }: { items: [string, ReactNode, string][] }) {
  return <section className="cluster-metrics" aria-label="Summary">
    {items.map(([label, value, note]) => <div key={label}>
      <span>{label}</span><strong>{value}</strong><small>{note}</small>
    </div>)}
  </section>
}
