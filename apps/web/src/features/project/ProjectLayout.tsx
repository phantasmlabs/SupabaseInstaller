import { hasBackupTab, loadClusterProject, projectSection } from '@/app/projectTabs'
import { serverOptions } from '../ha/projectServers'
import { useQuery } from '@tanstack/react-query'
import { sessionQueryOptions } from '@/api/session'
import { lazy, Suspense } from 'react'
import { AsyncState } from '@/components/app/AsyncState'
import { Navigate, Outlet, useMatch, useParams } from 'react-router-dom'
import { Card, CardContent } from '@/components/ui/card'

const ClusterProject = lazy(async () => ({ default: (await loadClusterProject()).ClusterProject }))

export function ProjectLayout() {
  const { projectId = '' } = useParams()
  const route = useMatch('/projects/:projectId/*')
  const section = route && projectSection('/' + route.params['*'])
  const session = useQuery({...sessionQueryOptions(), enabled:false}).data
  const bound = projectId.startsWith('ha.k3s-') && session?.k3sSocial?.id === projectId
  // Keep only this project's observer alive across sibling routes. It never
  // starts a request or polls. Leaving the project still drops the sample.
  const keep = bound && session.projectServers && !session.mustChangePassword && (session.clusterEdition ?? session.haPreflight)
  useQuery({
    ...serverOptions(keep ? projectId : undefined, session?.k3sSocial?.cluster),
    enabled: false, refetchInterval: false, notifyOnChangeProps: [],
  })
  if (section === 'backups' && !hasBackupTab(projectId, session)) {
    return <Navigate replace to={'/projects/' + encodeURIComponent(projectId) + '/overview'} />
  }
  if (projectId.startsWith('ha.') && (section === 'overview' || section === 'infrastructure' || (section === 'configuration' && !bound))) {
    return <Suspense fallback={<AsyncState variant="loading" />}><ClusterProject projectId={projectId} /></Suspense>
  }
  return <Outlet key={projectId} />
}

export function ComingSoonPage() {
  return <main className="page"><Card><CardContent className="empty-state"><h3>This server module is coming next</h3><p>The runtime is already managed from Overview.</p></CardContent></Card></main>
}
