import type { ReactNode } from 'react'
import { useLocation } from 'react-router-dom'
type Section = 'overview' | 'infrastructure' | 'settings'

export function ClusterWorkspace({ name, detail, panels, notice, actions }: {
  name: string
  detail: ReactNode
  panels: Partial<Record<Section, ReactNode>>
  notice?: ReactNode
  actions?: ReactNode
}) {
  const { pathname } = useLocation()
  const active = pathname.endsWith('/configuration') ? 'settings' : pathname.endsWith('/infrastructure') ? 'infrastructure' : 'overview'
  return <main className="page cluster-workspace">
    <header>
      <div><h1>{name}</h1><p>{detail}</p></div>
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
