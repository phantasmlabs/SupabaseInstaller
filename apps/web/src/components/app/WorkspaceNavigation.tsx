import { warmOnIntent } from '@/app/projectTabs'
import { PanelLeft } from 'lucide-react'
import { useEffect, useState } from 'react'
import { NavLink, useParams } from 'react-router-dom'
import { Button } from '@/components/ui/button'
import { Sheet, SheetContent, SheetHeader, SheetTitle } from '@/components/ui/sheet'

type Group = { label: string; items: readonly (readonly [path: string, label: string, load?: () => Promise<unknown>])[] }

export function WorkspaceNavigation({ section, groups }: {
  section: 'authentication' | 'functions'; groups: readonly Group[]
}) {
  const { projectId = '' } = useParams()
  const [compact, setCompact] = useState(() => typeof window !== 'undefined' && window.innerWidth <= 768)
  const [open, setOpen] = useState(false)
  useEffect(() => {
    if (typeof window.matchMedia !== 'function') return
    const query = window.matchMedia('(max-width: 768px)')
    const update = () => setCompact(query.matches)
    update()
    query.addEventListener('change', update)
    return () => query.removeEventListener('change', update)
  }, [])
  const prefix = section + '-navigation'
  const name = section === 'functions' ? 'Functions' : 'Authentication'
  const base = '/projects/' + encodeURIComponent(projectId) + '/' + section
  const navigation = <nav aria-label={name+' navigation'} className={prefix}>
    <header className={prefix+'-title'}><h1>{section === 'functions' ? 'Edge Functions' : name}</h1></header>
    {groups.map(group => {
      const id = section + '-' + group.label.toLowerCase()
      return <section key={id} className={prefix+'-group'} aria-labelledby={id}>
        <h2 id={id} className={prefix+'-label'}>{group.label.toUpperCase()}</h2>
        <ul className={prefix+'-list'}>
          {group.items.map(([path,label,load]) => <li key={path}>
            <NavLink {...warmOnIntent(load)} end={!path} to={path ? base+'/'+path : base} className={prefix+'-link'} onClick={() => setOpen(false)}>
              <span>{label}</span>
            </NavLink>
          </li>)}
        </ul>
      </section>
    })}
  </nav>
  if (!compact) return navigation
  return <>
    <Button variant="outline" className={prefix+'-trigger'} aria-haspopup="dialog" aria-expanded={open}
      aria-controls={prefix+'-panel'} onClick={() => setOpen(!open)}>
      <PanelLeft /> {open ? 'Close' : 'Open'} {section === 'functions' ? name : section} navigation
    </Button>
    <Sheet open={open} onOpenChange={setOpen}>
      <SheetContent id={prefix+'-panel'} side="left" className={prefix+'-sheet'}>
        <SheetHeader><SheetTitle>{name} navigation</SheetTitle></SheetHeader>
        {navigation}
      </SheetContent>
    </Sheet>
  </>
}
