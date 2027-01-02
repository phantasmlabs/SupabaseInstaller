import { Capabilities } from "./Capabilities"
import { ComputePanel } from '@/features/ha/ComputePanel'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Cloud, ChevronDown, Terminal, ChevronRight, Cpu, Database, HardDrive, MemoryStick, Network, Plus, RotateCw, Search } from 'lucide-react'
import { useProjectInventory, type ProjectRow } from "./useProjectInventory"
import { useState, type ReactNode } from 'react'
import { Link } from 'react-router-dom'
import { AsyncState } from '@/components/app/AsyncState'
import { PageHeader } from '@/components/app/PageHeader'
import { Badge } from '@/components/ui/badge'
import { Button, buttonVariants } from '@/components/ui/button'
import { Card, CardAction, CardContent, CardDescription, CardHeader, CardTitle } from '@/components/ui/card'
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from '@/components/ui/dropdown-menu'
import { Input } from '@/components/ui/input'
import { Skeleton } from '@/components/ui/skeleton'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { apiFetch } from '../../api/client'
import { sessionQueryOptions, useClusterEdition } from '../../api/session'
import { SocialProviders } from '../authentication/SocialProviders'
import type { HostResources, Project } from '../../api/types'

export function ProjectsPage() {
  const clusterEdition = useClusterEdition()
  const session = useQuery({ ...sessionQueryOptions(), enabled: false }).data
  const login = session?.k3sSocial
  const [showLogin, setShowLogin] = useState(false)
  const [search, setSearch] = useState('')
  const { rows: projects, loading, errors } = useProjectInventory(clusterEdition, !!session?.elastic, !!session?.compute)
  const resources = useQuery({ queryKey: ['host-resources'], queryFn: () => apiFetch<HostResources>('/api/host/resources'), staleTime: 30_000, retry: false })
  const term = search.trim().toLowerCase()
  const filteredProjects = projects.filter(p => [p.name, p.detail, p.cluster ? 'cluster' : 'single server']
    .some(value => value.toLowerCase().includes(term)))

  return (
    <main className="page projects-page space-y-5" data-density="dashboard">
      <div className="page-heading mb-0">
        <PageHeader eyebrow="Runtime orchestration" title="Projects"
          description={clusterEdition ? "Supabase stacks on this host and connected clusters." : "Independent official Supabase stacks on this host."}
          actions={<>
            {session && !session.mustChangePassword && <DeploymentLinks ssh={session.sshDeploy} cloud={session.aliyun} />}
            <Link className={buttonVariants()} to="/projects/new"><Plus data-icon="inline-start" />New project</Link>
          </>}
        />
      </div>
      <h2 className="sr-only">Host resources</h2>
      <section className="host-grid mb-0" aria-label="Host resources">
        <Metric icon={<Cpu />} label="CPU" loading={resources.isLoading} value={resources.data ? `${Math.round(resources.data.cpuPercent)}%` : 'Unavailable'} detail={resources.data ? `${resources.data.cpuCores} cores` : 'Live metrics unavailable'} />
        <Metric icon={<MemoryStick />} label="Memory" loading={resources.isLoading} value={resources.data ? `${formatBytes(resources.data.memoryUsedBytes)} / ${formatBytes(resources.data.memoryTotalBytes)}` : 'Unavailable'} detail={resources.data ? `${usagePercent(resources.data.memoryUsedBytes, resources.data.memoryTotalBytes)}% used` : 'Available memory'} />
        <Metric icon={<HardDrive />} label="Disk" loading={resources.isLoading} value={resources.data ? `${formatBytes(resources.data.diskUsedBytes)} / ${formatBytes(resources.data.diskTotalBytes)}` : 'Unavailable'} detail={resources.data ? `${usagePercent(resources.data.diskUsedBytes, resources.data.diskTotalBytes)}% used` : 'Server data volume'} />
      </section>

      <Card data-testid="projects-card" className="project-list">
        <CardHeader className="border-b max-sm:flex max-sm:flex-col max-sm:items-stretch">
          <CardTitle>All projects</CardTitle>
          <CardDescription aria-live="polite">
            {search.trim() ? filteredProjects.length + ' of ' : ''}{projects.length} {projects.length === 1 ? 'project' : 'projects'}
            {loading ? ' · Checking…' : errors.length ? ' · Partial inventory' : ''}
          </CardDescription>
          <CardAction className="w-full sm:w-64">
            <div className="relative">
              <Search aria-hidden="true" className="pointer-events-none absolute top-1/2 left-2.5 size-4 -translate-y-1/2 text-muted-foreground" />
              <Input aria-label="Search projects" value={search} onChange={(event) => setSearch(event.target.value)} placeholder="Search by project or domain" className="pl-8" />
            </div>
          </CardAction>
        </CardHeader>
        <CardContent className="p-0">
          {loading && !projects.length ? <AsyncState variant="loading" className="h-52 p-4" /> : null}
          {errors.map(({ label, query }) => <AsyncState key={label} variant="error" title={label + ' unavailable'}
            description={query.error?.message} onRetry={() => { void query.refetch() }} className="m-4" />)}
          {!loading && !errors.length && projects.length === 0 ? (
            <AsyncState
              variant="empty"
              title="No projects yet"
              description="Create a complete project from the guided configuration wizard."
              action={<Link className={buttonVariants()} to="/projects/new"><Plus data-icon="inline-start" />Create project</Link>}
              className="items-center px-6 text-center"
            />
          ) : null}
          {projects.length > 0 ? <ProjectsTable mixed={clusterEdition} projects={filteredProjects} /> : null}
        </CardContent>
      </Card>
      {!clusterEdition && session?.compute && <details className="compute-settings">
        <summary>Compute scaling</summary>
        <ComputePanel />
      </details>}
      {!clusterEdition && login && !projects.some(p => p.href === '/ha/capacity?target=' + encodeURIComponent(login.namespace + '/' + login.name)) && <Card>
        <CardHeader>
          <CardTitle>K3s social login</CardTitle>
          <CardDescription>{login.namespace}/{login.name} · {login.api}</CardDescription>
          <CardAction>
            <Button variant="outline" aria-expanded={showLogin} onClick={() => setShowLogin(!showLogin)}>
              {showLogin ? 'Hide providers' : 'Manage providers'}
            </Button>
          </CardAction>
        </CardHeader>
        {showLogin && <CardContent>
          <SocialProviders key={login.id} k3s projectId={login.id} />
        </CardContent>}
      </Card>}
    </main>
  )
}

function DeploymentLinks({ssh, cloud}: {ssh?: boolean; cloud?: boolean}) {
  const links = [
    ...(ssh ? [{to:'/ha/nodes?add=ssh', icon:Terminal, label:'Existing server (SSH)'}] : []),
    ...(cloud ? [{to:'/aliyun', icon:Cloud, label:'Alibaba Cloud'}] : []),
  ]
  if (!links.length) return null
  const style = buttonVariants({variant:'outline'})
  if (links.length === 1) {
    const {to, icon:Icon, label} = links[0]
    return <Link className={style} to={to}><Icon />{label}</Link>
  }
  return <DropdownMenu>
    <DropdownMenuTrigger className={style}>Deploy project <ChevronDown /></DropdownMenuTrigger>
    <DropdownMenuContent align="end" className="w-52">
      {links.map(({to, icon:Icon, label}) =>
        <DropdownMenuItem key={to} render={<Link to={to} />}><Icon />{label}</DropdownMenuItem>)}
    </DropdownMenuContent>
  </DropdownMenu>
}

function ProjectsTable({ projects, mixed }: { projects: ProjectRow[]; mixed: boolean }) {
  return (
    <Table>
      <TableHeader>
        <TableRow>
          <TableHead className="pl-5">Project</TableHead>
          {mixed && <TableHead className="deployment-column">Deployment</TableHead>}
          <TableHead>{mixed ? 'Status' : 'Health'}</TableHead>
          <TableHead className="pr-5 text-right"><span className="max-md:sr-only">Actions</span></TableHead>
        </TableRow>
      </TableHeader>
      <TableBody>
        {projects.length === 0 ? <TableRow><TableCell colSpan={mixed ? 4 : 3} className="h-24 text-center text-muted-foreground">No projects match your search.</TableCell></TableRow> : null}
        {projects.map((project) => (
          <TableRow key={project.href}>
            <TableCell className="pl-5">
              <div className="flex flex-wrap items-center gap-x-4">
                <Link className="project-identity flex items-center gap-3" to={project.href}>
                  <span className="inline-flex size-9 items-center justify-center rounded-lg border bg-muted/40 text-primary">{project.cluster ? <Network className="size-4" /> : <Database className="size-4" />}</span>
                  <span className="min-w-0">
                    <strong className="block truncate font-medium">{project.name}</strong>
                    <span className="block truncate text-xs text-muted-foreground">{mixed && <span className="deployment-mobile">{project.cluster ? 'Cluster' : 'Single server'} · </span>}{project.detail}</span>
                  </span>
                </Link>
                {project.observation && <Capabilities {...project.observation} />}
              </div>
            </TableCell>
            {mixed && <TableCell className="deployment-column text-muted-foreground">{project.cluster ? 'Cluster' : 'Single server'}</TableCell>}
            <TableCell><div className="project-health flex items-center gap-2"><span className={`size-1.5 rounded-full ${healthDotClass(project.status.toUpperCase())}`} aria-hidden="true" /><Badge variant={healthBadgeVariant(project.status.toUpperCase())}>{labelHealth(project.status.toUpperCase())}</Badge></div></TableCell>
            <TableCell className="pr-5"><div className="flex items-center justify-end gap-2">{project.single && <RetryProjectButton project={project.single} />}<Link aria-label="View Details" className={buttonVariants({variant:'secondary',size:'sm', className:'project-open'})} to={project.href}><span className="max-md:hidden">View Details</span><ChevronRight className="md:hidden" size={17} /></Link></div></TableCell>
          </TableRow>
        ))}
      </TableBody>
    </Table>
  )
}

function RetryProjectButton({ project }: { project: Project }) {
  const queryClient = useQueryClient()
  const [message, setMessage] = useState('')
  const retry = useMutation({
    mutationFn: () => apiFetch<{ projectId: string; operationId: string }>(`/api/projects/${project.id}/retry`, { method: 'POST' }),
    onMutate: () => setMessage('Retrying project…'),
    onSuccess: async () => {
      await queryClient.invalidateQueries({ queryKey: ['projects'] })
      setMessage('Retry queued')
    },
    onError: () => setMessage(''),
  })
  if (project.status !== 'FAILED') return null
  return <div className="flex items-center gap-2"><Button variant="secondary" size="sm" aria-label={`Retry ${project.name}`} disabled={retry.isPending} onClick={() => retry.mutate()}>{retry.isPending ? <RotateCw className="animate-spin" /> : <RotateCw />}{retry.isPending ? 'Retrying…' : 'Retry'}</Button>{message && <span className="sr-only" role="status">{message}</span>}</div>
}

function Metric({ icon, label, loading, value, detail }: { icon: ReactNode; label: string; loading: boolean; value: string; detail: string }) {
  return <Card size="sm"><CardContent className="flex items-center gap-3"><span className="inline-flex size-9 items-center justify-center rounded-md bg-muted text-muted-foreground">{icon}</span><div className="min-w-0"><span className="block text-xs font-medium tracking-wide text-muted-foreground uppercase">{label}</span>{loading ? <><Skeleton data-testid="resource-skeleton" className="mt-1 h-5 w-24" /><Skeleton className="mt-1 h-3 w-16" /></> : <><strong className="block truncate text-base">{value}</strong><p className="m-0 text-xs text-muted-foreground">{detail}</p></>}</div></CardContent></Card>
}

function formatBytes(bytes: number) { if (!Number.isFinite(bytes) || bytes < 0) return '—'; const units = ['B', 'KB', 'MB', 'GB', 'TB']; let value = bytes; let unit = 0; while (value >= 1024 && unit < units.length - 1) { value /= 1024; unit += 1 } return `${unit === 0 ? Math.round(value) : value.toFixed(1)} ${units[unit]}` }
function usagePercent(used: number, total: number) { if (!Number.isFinite(used) || !Number.isFinite(total) || total <= 0) return '—'; return Math.min(100, Math.max(0, (used / total) * 100)).toFixed(0) }
function labelHealth(health: string) { return health.charAt(0) + health.slice(1).toLowerCase() }
function healthBadgeVariant(health: string) { return health === 'HEALTHY' ? 'default' : ['UNHEALTHY', 'DEGRADED', 'FENCED', 'MISMATCH'].includes(health) ? 'destructive' : 'outline' }
function healthDotClass(health: string) { return health === 'HEALTHY' ? 'bg-primary' : ['UNHEALTHY', 'DEGRADED', 'FENCED', 'MISMATCH'].includes(health) ? 'bg-destructive' : 'bg-muted-foreground' }
