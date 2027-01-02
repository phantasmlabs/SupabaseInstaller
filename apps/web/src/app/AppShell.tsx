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
import { sessionQueryOptions, sessionView, useRemoteNodes } from '../api/session'
import type { Project } from '../api/types'

export function AuthenticatedShell() {
  const session = useQuery({ ...sessionQueryOptions(), retry: false })
  if (session.isLoading) return <div className="splash">Loading workspace…</div>
  if (session.isError) return <Navigate to="/login" replace />
  if (session.data?.role && session.data.role !== 'admin') return <ObserverPage key={sessionView(session.data)} account={session.data}/>
  return <AppShell key={sessionView(session.data)} />
}

export function AppShell() {
  const remoteNodes = useRemoteNodes()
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
  const isOverview = Boolean(matchPath('/', projectPath) || matchPath('/overview', projectPath))
  const isAuthentication = Boolean(matchPath({ path: '/authentication', end: false }, projectPath))
  const isFunctions = Boolean(matchPath({ path: '/functions', end: false }, projectPath))
  const isFunctionsIndex = Boolean(matchPath('/functions', projectPath))
  const isBackups = Boolean(matchPath('/backups', projectPath))
  const isConfiguration = Boolean(matchPath('/configuration', projectPath))
  const showSidebar = !isProjectsLanding && !isProjectCreation
  const session = useQuery({ ...sessionQueryOptions(), enabled: false }).data
  const [dismissHover, setDismissHover] = useState(false)
  const [switching, setSwitching] = useState(false)
  const bound = session?.k3sSocial
  const list = isProjectRoute && (switching || !bound || bound.id !== projectId)
  type Names = { projects: Pick<Project, 'id' | 'name'>[] }
  const { data } = useQuery({
    enabled: list,
    queryKey: ['projects', 'names'],
    queryFn: () => apiFetch<Names>('/api/projects?view=names'),
    initialData: () => queryClient.getQueryData<Names>(['projects']),
    initialDataUpdatedAt: () => queryClient.getQueryState(['projects'])?.dataUpdatedAt,
  })
  const projects = data?.projects ?? []
  const [projectSearch, setProjectSearch] = useState('')
  const activeProject = bound && bound.id === projectId ? bound : projects.find((project) => project.id === projectId)
  const searchTerm = projectSearch.trim().toLocaleLowerCase()
  const visibleProjects = searchTerm ? projects.filter(project => project.name.toLocaleLowerCase().includes(searchTerm)) : projects
  const logout = useMutation({
    mutationFn: () => apiFetch('/api/session', { method: 'DELETE' }),
    onSuccess: () => {
      setCSRFToken('')
      queryClient.clear()
      navigate('/login', { replace: true })
    },
  })
  return (
      <SidebarProvider defaultOpen={false}>
      {showSidebar && <Sidebar collapsible="icon" className={dismissHover ? 'primary-sidebar hover-dismissed' : 'primary-sidebar'}>
          <SidebarContent
            onPointerLeave={() => setDismissHover(false)}
            onClickCapture={event => {
              // A pointer selection should uncover the next menu immediately.
              // Keyboard activation, modified clicks and pinned rails keep their behavior.
              if (event.detail && !event.ctrlKey && !event.metaKey && !event.altKey && !event.shiftKey &&
                  event.target instanceof Element && event.target.closest('a[href]') &&
                  event.currentTarget.closest('[data-slot="sidebar"][data-state="collapsed"]')) {
                setDismissHover(true)
              }
            }}
          >
            {!isProjectRoute && <nav aria-label="Main navigation">
              <SidebarMenu>
                <SidebarMenuItem>
                  <SidebarMenuButton className="primary-sidebar-menu-button" collapsibleIcon={false} isActive={isProjectsLanding} render={<NavLink to="/projects" end />}>
                    <Boxes /> <span>Projects</span>
                  </SidebarMenuButton>
                </SidebarMenuItem>
              </SidebarMenu>
            </nav>}
            {isProjectRoute && projectId && <nav aria-label="Project navigation" className="primary-project-navigation">
              <SidebarMenu>
                <SidebarMenuItem><SidebarMenuButton className="primary-sidebar-menu-button" collapsibleIcon={false} isActive={isOverview} render={<Link to={`/projects/${projectId}/overview`} title="Project Overview" aria-current={isOverview ? 'page' : undefined} />}><LayoutDashboard /><span>Project Overview</span></SidebarMenuButton></SidebarMenuItem>
                <SidebarMenuItem><SidebarMenuButton className="primary-sidebar-menu-button" collapsibleIcon={false} isActive={isAuthentication} render={<Link to={`/projects/${projectId}/authentication`} title="Authentication" aria-current={isAuthentication ? 'page' : undefined} />}><ShieldCheck /><span>Authentication</span></SidebarMenuButton></SidebarMenuItem>
                <SidebarMenuItem><SidebarMenuButton className="primary-sidebar-menu-button" collapsibleIcon={false} isActive={isFunctions} render={<Link to={`/projects/${projectId}/functions`} title="Edge Functions" aria-current={isFunctionsIndex ? 'page' : undefined} />}><Code2 /><span>Edge Functions</span></SidebarMenuButton></SidebarMenuItem>
                <SidebarMenuItem><SidebarMenuButton className="primary-sidebar-menu-button" collapsibleIcon={false} isActive={isBackups} render={<Link to={`/projects/${projectId}/backups`} title="Backups" aria-current={isBackups ? 'page' : undefined} />}><DatabaseBackup /><span>Backups</span></SidebarMenuButton></SidebarMenuItem>
                <SidebarMenuItem><SidebarMenuButton className="primary-sidebar-menu-button" collapsibleIcon={false} isActive={isConfiguration} render={<Link to={`/projects/${projectId}/configuration`} title="Project Settings" aria-current={isConfiguration ? 'page' : undefined} />}><Settings /><span>Project Settings</span></SidebarMenuButton></SidebarMenuItem>
              </SidebarMenu>
            </nav>}
          </SidebarContent>
      </Sidebar>}
      <SidebarInset>
        <header className="topbar" data-density="dashboard" aria-label="Dashboard header">
          {showSidebar && <ResponsiveSidebarTrigger />}
          <div className="topbar-left">
            <Link className="workspace-home" to="/projects" aria-label="Workspace home"><Database size={18} /><span>Supabase Manager</span></Link>
            {isProjectRoute && <><span className="topbar-slash" aria-hidden="true" /><DropdownMenu onOpenChange={(open) => { setSwitching(open); if (!open) setProjectSearch('') }}><DropdownMenuTrigger className="topbar-project-trigger" aria-label="Show projects"><Database /><span>{activeProject?.name ?? projectId}</span><ChevronsUpDown /></DropdownMenuTrigger><DropdownMenuContent className="topbar-menu topbar-project-menu" sideOffset={8} align="start"><label className="topbar-project-search"><Search /><input aria-label="Find projects" autoFocus value={projectSearch} onChange={(event) => setProjectSearch(event.target.value)} placeholder="Find projects..." /></label>{visibleProjects.map((project) => <DropdownMenuItem key={project.id} render={<Link to={`/projects/${encodeURIComponent(project.id)}/overview`} />} className="topbar-menu-item" data-current={project.id === projectId || undefined}><span>{project.name}</span>{project.id === projectId && <span className="topbar-menu-current">✓</span>}</DropdownMenuItem>)}<DropdownMenuSeparator /><DropdownMenuItem render={<Link to="/projects/new" />} className="topbar-menu-item topbar-menu-create"><Plus /><span>New project</span></DropdownMenuItem></DropdownMenuContent></DropdownMenu><span className="topbar-slash" aria-hidden="true" /><DropdownMenu><DropdownMenuTrigger className="topbar-project-trigger topbar-branch-trigger" aria-label="Show branches"><span>main</span><Badge variant="outline">Local</Badge><ChevronsUpDown /></DropdownMenuTrigger><DropdownMenuContent className="topbar-menu topbar-branch-menu" sideOffset={8} align="start"><DropdownMenuRadioGroup value="main"><DropdownMenuRadioItem value="main" className="topbar-menu-item"><span>main</span><Badge variant="outline">Local</Badge></DropdownMenuRadioItem></DropdownMenuRadioGroup></DropdownMenuContent></DropdownMenu></>}
            {!isProjectRoute && <span className="edition-label">Standalone</span>}
          </div>
          {isProjectRoute && projectId && <StudioLink projectId={projectId} />}
          {remoteNodes && !isProjectRoute && <nav aria-label="Workspace" className="workspace-nav">
            <NavLink to="/projects">Projects</NavLink>
            <NavLink to="/nodes">Servers</NavLink>
            <NavLink to="/settings">Settings</NavLink>
          </nav>}
            <DropdownMenu>
              <DropdownMenuTrigger render={<button className="account-trigger" aria-label="Account" />}>
                <UserCircle /><span>Account</span>
              </DropdownMenuTrigger>
              <DropdownMenuContent side="bottom" align="end">
                <DropdownMenuItem render={<NavLink to="/settings" />}><ServerCog /> Manager settings</DropdownMenuItem>
                <DropdownMenuItem variant="destructive" disabled={logout.isPending} onClick={() => logout.mutate()}><LogOut /> Sign out</DropdownMenuItem>
              </DropdownMenuContent>
            </DropdownMenu>
        </header>
        <div className="content-shell"><Outlet /></div>
      </SidebarInset>
    </SidebarProvider>
  )
}

function ResponsiveSidebarTrigger() {
  const { isMobile, openMobile, setOpenMobile, state } = useSidebar()
  const { key } = useLocation()
  useEffect(() => { setOpenMobile(false) }, [key, setOpenMobile])
  const isOpen = isMobile ? openMobile : state === 'expanded'
  return <SidebarTrigger className="desktop-sidebar-trigger" aria-label={isOpen ? 'Close sidebar' : 'Open sidebar'} />
}
