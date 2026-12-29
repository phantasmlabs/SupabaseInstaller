import { useHAPreflight } from '@/api/session'
import { NavLink } from 'react-router-dom'
import { buttonVariants } from '@/components/ui/button'

const destinations = [
  ['/projects', 'Projects'],
  ['/ha/clusters', 'Operations', true],
  ['/ha/nodes', 'Nodes'],
  ['/ha/backups', 'Backups'],
  ['/ha/preflight', 'Cluster preflight', true],
] as const

export function HANavigation() {
  const native = useHAPreflight()
  return <nav aria-label="Deployment navigation" className="flex flex-wrap gap-1">
    {destinations.filter(item => native || !item[2]).map(([path, label]) => <NavLink key={path} to={path} end
      className={({ isActive }) => buttonVariants({ variant: isActive ? 'secondary' : 'ghost', size: 'sm' })}>
      {label}
    </NavLink>)}
  </nav>
}
