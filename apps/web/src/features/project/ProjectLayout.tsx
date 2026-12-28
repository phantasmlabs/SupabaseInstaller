import { Navigate, Outlet, useLocation, useParams } from 'react-router-dom'
import { Card, CardContent } from '@/components/ui/card'

export function ProjectLayout() {
  const { projectId = '' } = useParams()
  const { pathname } = useLocation()
  if (projectId.startsWith('ha.') && !/\/authentication(?:\/|$)/.test(pathname)) return <Navigate to="/" replace />
  return <Outlet key={projectId} />
}

export function ComingSoonPage() {
  return <main className="page"><Card><CardContent className="empty-state"><h3>This server module is coming next</h3><p>The runtime is already managed from Overview.</p></CardContent></Card></main>
}
