import { hasBackupTab, loadClusterProject, projectSection, projectTabs, warmOnIntent } from './projectTabs'
import { ObserverPage } from '../features/settings/AccessPanel'
import { StudioLink } from '../features/project/StudioLink'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { useEffect, useState } from 'react'
import { Cloud, Boxes, ChevronsUpDown, Code2, Database, DatabaseBackup, LayoutDashboard, LogOut, Plus, Search, ServerCog, Settings, ShieldCheck, UserCircle } from 'lucide-react'
import { Link, matchPath, NavLink, Navigate, Outlet, useLocation, useNavigate } from 'react-router-dom'
import { apiFetch, setCSRFToken } from '../api/client'
import {
  Sidebar,
  SidebarContent,
  SidebarFooter,
  SidebarInset,
  SidebarMenu,
  SidebarMenuButton,
  SidebarMenuItem,
  SidebarProvider,
  SidebarTrigger,
  useSidebar,
} from '../components/ui/sidebar'
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuRadioGroup,
  DropdownMenuRadioItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from '../components/ui/dropdown-menu'
import { Badge } from '../components/ui/badge'
import { sessionQueryOptions, useClusterEdition } from '../api/session'
import { useProjectInventory } from '../features/projects/useProjectInventory'

export function AuthenticatedShell() {
  const session = useQuery({ ...sessionQueryOptions(), retry: false })
  if (session.isLoading) return <div className="splash">Loading workspace…</div>
  if (session.isError) return <Navigate to="/login" replace />
  if (session.data?.role && session.data.role !== 'admin') return <ObserverPage account={session.data}/>
  return <AppShell />
}

const tabIcons = { overview: LayoutDashboard, authentication: ShieldCheck, functions: Code2,
  backups: DatabaseBackup, infrastructure: ServerCog, configuration: Settings }

export function AppShell() {
  const clusterEdition = useClusterEdition()
  const navigate = useNavigate()
  const location = useLocation()
  const queryClient = useQueryClient()
  const { pathname } = location
  const projectMatch = matchPath({ path: '/projects/:projectId', end: false }, pathname)
  const projectId = projectMatch?.params.projectId
  const isProjectsLanding = Boolean(matchPath('/projects', pathname))
  const isProjectCreation = Boolean(matchPath('/projects/new', pathname))
  const isProjectRoute = Boolean(projectId) && !isProjectCreation
  const projectPath = projectMatch ? pathname.slice(projectMatch.pathnameBase.length) || '/' : '/'
  const activeTab = projectSection(projectPath)
  const showSidebar = !isProjectsLanding && !isProjectCreation && !pathname.startsWith('/ha/')
  const session = useQuery({ ...sessionQueryOptions(), enabled: false }).data
  const cluster = projectId?.startsWith('ha.')
  const [dismissHover, setDismissHover] = useState(false)
  const [switching, setSwitching] = useState(false)
  const bound = projectId?.startsWith('ha.k3s-') && session?.k3sSocial?.id === projectId
  const boundName = bound ? session?.k3sSocial?.name : undefined
  const list = isProjectRoute && (switching || !boundName)
  const inventory = useProjectInventory(clusterEdition && list && (switching || !!cluster), !!session?.elastic, !!session?.compute, list)
  const projects = inventory.rows.filter(row => row.href.startsWith('/projects/')).map(row => ({ name: row.name, id: decodeURIComponent(row.href.split('/')[2]) }))
  const [projectSearch, setProjectSearch] = useState('')
  const activeProject = projects.find((project) => project.id === projectId)
  const visibleProjects = projects.filter((project) => project.name.toLocaleLowerCase().includes(projectSearch.trim().toLocaleLowerCase()))
  const logout = useMutation({
    mutationFn: () => apiFetch('/api/session', { method: 'DELETE' }),
    onSuccess: () => {
      setCSRFToken('')
      queryClient.clear()
      navigate('/login', { replace: true })
    },
  })
  const account = (
    <DropdownMenu>
      <DropdownMenuTrigger render={showSidebar
        ? <SidebarMenuButton className="primary-sidebar-menu-button" aria-label="Account" collapsibleIcon={false} />
        : <button className="account-trigger" aria-label="Account" />}>
        <UserCircle /><span>Account</span>
      </DropdownMenuTrigger>
      <DropdownMenuContent side={showSidebar ? 'right' : 'bottom'} align="end">
        {session?.aliyun && <DropdownMenuItem render={<NavLink to="/aliyun" />}><Cloud /> Alibaba Cloud</DropdownMenuItem>}
        <DropdownMenuItem render={<NavLink to="/settings" />}><ServerCog /> Manager settings</DropdownMenuItem>
        <DropdownMenuItem variant="destructive" disabled={logout.isPending} onClick={() => logout.mutate()}><LogOut /> Sign out</DropdownMenuItem>
      </DropdownMenuContent>
    </DropdownMenu>
  )
  return (
      <SidebarProvider defaultOpen={false}>
      {showSidebar && <Sidebar collapsible="icon" className="primary-sidebar">
          <SidebarContent>
            {!isProjectRoute && <nav aria-label="Main navigation">
              <SidebarMenu>
                <SidebarMenuItem>
                  <SidebarMenuButton className="primary-sidebar-menu-button" collapsibleIcon={false} isActive={isProjectsLanding} render={<NavLink to="/projects" end />}>
                    <Boxes /> <span>Projects</span>
                  </SidebarMenuButton>
                </SidebarMenuItem>
              </SidebarMenu>
            </nav>}
            {isProjectRoute && projectMatch && <nav aria-label="Project navigation" className="primary-project-navigation"
              data-dismiss-hover={dismissHover || undefined} onPointerLeave={() => setDismissHover(false)}
              onClick={event => { if (event.detail && (event.target as Element).closest('a')) setDismissHover(true) }}>
              <SidebarMenu>
                {projectTabs.map(({ path, label, load }) => {
                  if (path === 'infrastructure' && !cluster) return null
                  if (path === 'backups' && !hasBackupTab(projectId!, session)) return null
                  const Icon = tabIcons[path]
                  const current = path === activeTab
                  const clusterPanel = cluster && (path === 'overview' || (path === 'configuration' && !bound))
                  const warm = warmOnIntent(current ? undefined : clusterPanel ? loadClusterProject : load)
                  const destination = path === 'authentication' && cluster ? 'authentication/sign-in-providers' : path
                  return <SidebarMenuItem key={path}>
                    <SidebarMenuButton className="primary-sidebar-menu-button" collapsibleIcon={false} isActive={current}
                      render={<Link to={projectMatch.pathnameBase + '/' + destination} title={label}
                        {...warm} aria-current={current ? 'page' : undefined} />}>
                      <Icon /><span>{label}</span>
                    </SidebarMenuButton>
                  </SidebarMenuItem>
                })}
              </SidebarMenu>
            </nav>}
          </SidebarContent>
          <SidebarFooter>{account}</SidebarFooter>
      </Sidebar>}
      <SidebarInset>
        <header className="topbar" data-density="dashboard" aria-label="Dashboard header">
          {showSidebar && <ResponsiveSidebarTrigger />}
          <div className="topbar-left">
            <Link className="topbar-logo" to="/projects" aria-label="Workspace home"><Database size={18} /></Link>
            {isProjectRoute && <><span className="topbar-slash" aria-hidden="true" /><DropdownMenu onOpenChange={(open) => { setSwitching(open); if (!open) setProjectSearch('') }}><DropdownMenuTrigger className="topbar-project-trigger" aria-label="Show projects"><Database /><span>{boundName ?? activeProject?.name ?? projectId}</span><ChevronsUpDown /></DropdownMenuTrigger><DropdownMenuContent className="topbar-menu topbar-project-menu" sideOffset={8} align="start"><label className="topbar-project-search"><Search /><input aria-label="Find projects" autoFocus value={projectSearch} onChange={(event) => setProjectSearch(event.target.value)} placeholder="Find projects..." /></label>{visibleProjects.map((project) => <DropdownMenuItem key={project.id} render={<Link to={`/projects/${encodeURIComponent(project.id)}/overview`} />} className="topbar-menu-item" data-current={project.id === projectId || undefined}><span>{project.name}</span>{project.id === projectId && <span className="topbar-menu-current">✓</span>}</DropdownMenuItem>)}<DropdownMenuSeparator /><DropdownMenuItem render={<Link to="/projects/new" />} className="topbar-menu-item topbar-menu-create"><Plus /><span>New project</span></DropdownMenuItem></DropdownMenuContent></DropdownMenu><span className="topbar-slash" aria-hidden="true" /><DropdownMenu><DropdownMenuTrigger className="topbar-project-trigger topbar-branch-trigger" aria-label="Show branches"><span>main</span><Badge variant="outline">{cluster ? 'Cluster' : 'Local'}</Badge><ChevronsUpDown /></DropdownMenuTrigger><DropdownMenuContent className="topbar-menu topbar-branch-menu" sideOffset={8} align="start"><DropdownMenuRadioGroup value="main"><DropdownMenuRadioItem value="main" className="topbar-menu-item"><span>main</span><Badge variant="outline">{cluster ? 'Cluster' : 'Local'}</Badge></DropdownMenuRadioItem></DropdownMenuRadioGroup></DropdownMenuContent></DropdownMenu></>}
            {!isProjectRoute && clusterEdition && <span className="edition-label">Cluster</span>}
          </div>
          {isProjectRoute && projectId && (cluster || activeTab !== 'overview') && <StudioLink projectId={projectId} />}
          {(clusterEdition || session?.sshDeploy || session?.aliyun) && !isProjectRoute && <nav aria-label="Workspace" className="workspace-nav">
            <NavLink to="/projects">Projects</NavLink>
            <NavLink to="/ha/nodes">Servers</NavLink>
            <NavLink to="/settings">Settings</NavLink>
          </nav>}
          {!showSidebar && account}
        </header>
        <div className="content-shell"><Outlet /></div>
      </SidebarInset>
    </SidebarProvider>
  )
}

function ResponsiveSidebarTrigger() {
  const { isMobile, openMobile, setOpenMobile } = useSidebar()
  const { key } = useLocation()
  useEffect(() => { setOpenMobile(false) }, [key, setOpenMobile])
  if (!isMobile) return null
  return <SidebarTrigger className="desktop-sidebar-trigger" aria-label={openMobile ? 'Close sidebar' : 'Open sidebar'} />
}
