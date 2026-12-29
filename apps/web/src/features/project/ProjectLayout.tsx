import { useQuery } from '@tanstack/react-query'
import { sessionQueryOptions } from '@/api/session'
import { CapacityProject, HAClustersPage, RecoveryProject } from '../ha/HAClustersPage'
import { Outlet, useLocation, useParams } from 'react-router-dom'
import { Card, CardContent } from '@/components/ui/card'

export function ProjectLayout() {
  const { projectId = '' } = useParams()
  const { pathname } = useLocation()
  const binding = useQuery({...sessionQueryOptions(), enabled:false}).data?.k3sSocial
  if (projectId.startsWith('ha.k3s-') && binding?.id === projectId && /\/configuration\/?$/.test(pathname)) return <Outlet key={projectId} />
  if (projectId.startsWith('ha.') && /\/(overview|configuration|infrastructure)\/?$/.test(pathname)) {
    if (projectId.startsWith('ha.recovery-')) return <RecoveryProject />
    if (/^ha\.[a-f0-9]{32}$/.test(projectId)) return <HAClustersPage />
    if (/^ha\.(k3s-|monitor-)/.test(projectId)) return <CapacityProject />
  }
  return <Outlet key={projectId} />
}

export function ComingSoonPage() {
  return <main className="page"><Card><CardContent className="empty-state"><h3>This server module is coming next</h3><p>The runtime is already managed from Overview.</p></CardContent></Card></main>
}
