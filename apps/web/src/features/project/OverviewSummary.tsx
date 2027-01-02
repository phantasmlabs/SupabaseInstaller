import { Database } from 'lucide-react'
import type { ReactNode } from 'react'
import type { Services } from '@/api/types'
import { Card, CardContent } from '@/components/ui/card'
import { ServiceTable } from './ServiceTable'

export function OverviewSummary({ children, database, detail }: { children: ReactNode; database: string; detail: ReactNode }) {
  return <section className="project-overview-hero" data-testid="project-overview-hero">
    <div className="project-overview-facts">{children}</div>
    <aside className="project-overview-runtime" aria-label="Runtime summary">
      <div className="project-overview-runtime-grid" aria-hidden="true" />
      <div className="project-overview-runtime-card">
        <span className="project-overview-runtime-icon"><Database /></span>
        <div className="min-w-0 [overflow-wrap:anywhere]"><strong>Primary Database</strong><p>{database}</p><small>{detail}</small></div>
      </div>
    </aside>
  </section>
}

export function OverviewFact({ icon, label, value, detail, critical }: { critical?: boolean; icon: ReactNode; label: string; value: string; detail: ReactNode }) {
  return <article className="project-overview-fact"><span className="project-overview-fact-icon">{icon}</span><div><p>{label}</p><strong title={value} data-critical={critical || undefined}>{value}</strong><small>{detail}</small></div></article>
}

export function OverviewServices({ services, selected = false }: { services: Partial<Services>; selected?: boolean }) {
  return <section className="project-overview-services">
    <div className="project-overview-section-heading">
      <div><h2>Services</h2><p>Components selected for this runtime.</p></div>
      <span>{Object.values(services).some(value => value != null)
        ? Object.values(services).filter(Boolean).length + (selected ? ' enabled' : ' active') : 'Not reported'}</span>
    </div>
    <Card data-testid="overview-services-card"><CardContent className="p-0"><ServiceTable services={services} /></CardContent></Card>
  </section>
}
