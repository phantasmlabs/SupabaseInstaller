import { NavLink } from 'react-router-dom'
import { buttonVariants } from '@/components/ui/button'

const destinations = [
  ['/projects', 'Projects'],
  ['/ha/clusters', 'Operations'],
  ['/ha/nodes', 'Nodes'],
  ['/ha/backups', 'Backups'],
  ['/ha/preflight', 'Cluster preflight'],
]

export function HANavigation() {
  return <nav aria-label="Deployment navigation" className="flex flex-wrap gap-1">
    {destinations.map(([path, label]) => <NavLink key={path} to={path} end
      className={({ isActive }) => buttonVariants({ variant: isActive ? 'secondary' : 'ghost', size: 'sm' })}>
      {label}
    </NavLink>)}
  </nav>
}
