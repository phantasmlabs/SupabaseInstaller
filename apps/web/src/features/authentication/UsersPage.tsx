import { LoginTrends } from './LoginTrends'
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuTrigger } from '@/components/ui/dropdown-menu'
import { Sheet, SheetContent, SheetHeader, SheetTitle } from '@/components/ui/sheet'
import { ArrowDownNarrowWide, Check, ChevronDown, History, RefreshCw, Search, UserPlus, UserRound, LockKeyhole, Mail, X } from 'lucide-react'
import { AlertDialog, AlertDialogCancel, AlertDialogContent, AlertDialogFooter, AlertDialogHeader, AlertDialogTitle } from '@/components/ui/alert-dialog'
import { Checkbox } from '@/components/ui/checkbox'
import { toast } from 'sonner'
import { LoginReport } from './SocialActivity'
import { useState } from 'react'
import { useMutation, useQuery } from '@tanstack/react-query'
import { useParams } from 'react-router-dom'
import { apiFetch } from '@/api/client'
import type { AuthUser } from '@/api/types'
import { providerLabel } from './ProviderSheet'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { CopyButton } from '@/components/app/CopyButton'
import { channels } from './SocialCredentials'

type CreateUserInput = { email: string; password: string; email_confirm: boolean }

const display = (provider: string) => channels.find(c => 'custom:' + c.id === provider)?.name ?? providerLabel(provider)

function displayName(user: AuthUser) {
  for (const key of ['display_name', 'name', 'full_name', 'nickname', 'preferred_username', 'user_name']) {
    const value = user.user_metadata?.[key]
    if (typeof value === 'string' && value.trim()) return value.trim()
  }
  return ''
}

// User metadata is editable. Don't make an administrator's browser load
// arbitrary URLs from it. The SDK still receives the provider's original URL.
const avatarDomains = [
  'douyinpic.com', 'byteimg.com', 'byteacctimg.com', 'pstatp.com', 'douyincdn.com',
  'tiktokcdn.com', 'tiktokcdn-us.com', 'tiktokcdn-eu.com', 'tiktokcdn-in.com',
  'qlogo.cn', 'qpic.cn', 'sinaimg.cn', 'sinaimg.com', 'alipayobjects.com', 'tfsimg.alipay.com',
  'alicdn.com', 'taobaocdn.com', 'tbcdn.cn', 'googleusercontent.com', 'avatars.githubusercontent.com',
  'pbs.twimg.com', 'cdn.discordapp.com', 'fbcdn.net', 'avatars.slack-edge.com',
]

function avatarURL(user: AuthUser) {
  for (const value of [user.user_metadata?.avatar_url, user.user_metadata?.picture]) {
    if (typeof value !== 'string' || !URL.canParse(value)) continue
    const url = new URL(value)
    if (url.protocol === 'https:' && !url.username && !url.password && !url.port &&
      avatarDomains.some(domain => url.hostname === domain || url.hostname.endsWith('.' + domain))) return url.href
  }
  return ''
}

function UserAvatar({ name, src }: { name: string; src: string }) {
  const [failed, setFailed] = useState(false)
  return <span className="auth-user-avatar" aria-hidden="true" title={name}>
    {src && !failed
      ? <img className="size-6 rounded-full object-cover" src={src} alt="" loading="lazy" referrerPolicy="no-referrer" onError={() => setFailed(true)} />
      : Array.from(name)[0]?.toUpperCase() || <UserRound />}
  </span>
}

function dateLabel(value: string | undefined) {
  if (!value) return '—'
  const date = new Date(value)
  if (Number.isNaN(date.getTime())) return '—'
  const weekday = ['Sun', 'Mon', 'Tue', 'Wed', 'Thu', 'Fri', 'Sat'][date.getDay()]
  const month = ['Jan', 'Feb', 'Mar', 'Apr', 'May', 'Jun', 'Jul', 'Aug', 'Sep', 'Oct', 'Nov', 'Dec'][date.getMonth()]
  const offset = -date.getTimezoneOffset()
  const sign = offset >= 0 ? '+' : '-'
  const offsetHours = String(Math.floor(Math.abs(offset) / 60)).padStart(2, '0')
  const offsetMinutes = String(Math.abs(offset) % 60).padStart(2, '0')
  return `${weekday} ${String(date.getDate()).padStart(2, '0')} ${month} ${date.getFullYear()} ${String(date.getHours()).padStart(2, '0')}:${String(date.getMinutes()).padStart(2, '0')}:${String(date.getSeconds()).padStart(2, '0')} GMT${sign}${offsetHours}${offsetMinutes}`
}

export function UsersPage() {
  const { projectId = '' } = useParams()
  return <Directory key={projectId} project={projectId} />
}

function Directory({ project }: { project: string }) {
  const [page, setPage] = useState(1)
  const [search, setSearch] = useState('')
  const [provider, setProvider] = useState('')
  const path = `/api/projects/${encodeURIComponent(project)}/auth/users?page=${page}`
  const users = useQuery({
    queryKey: [path], queryFn: () => apiFetch<{ users: AuthUser[] | null }>(path),
    retry: false, gcTime: 0,
  })
  const [action,setAction] = useState<'invite' | 'create' | null>(null)
  const add = useMutation({
    gcTime: 0,
    mutationFn: (input: CreateUserInput | { email: string }) => apiFetch<AuthUser>(
      `/api/projects/${encodeURIComponent(project)}/auth/users${'password' in input ? '' : '/invite'}`,
      { method: 'POST', body: JSON.stringify(input) }),
    onSuccess: (_, input) => {
      toast.success('password' in input ? 'User created' : 'Invitation sent')
      setAction(null)
      void users.refetch()
      add.reset()
    },
    onError: error => { toast.error(error.message); add.reset() },
  })
  const close = () => { if (!add.isPending) setAction(null) }
  const all = users.data?.users ?? []
  const [audit, setAudit] = useState(false)
  const [field, setField] = useState('email')
  const [selected, setSelected] = useState<string[]>([])
  const [hidden, setHidden] = useState<string[]>(['Phone','Provider type','Created at'])
  const [ascending, setAscending] = useState(true)
  const needle = search.trim().toLowerCase()
  const visible = all.filter(user => (!provider || user.identities?.some(i => i.provider === provider)) &&
    Object.entries({id:user.id,email:user.email,phone:user.phone,name:displayName(user)}).some(([key,value]) =>
      (field === 'provider' || field === 'all' || field === key) && (!needle || value?.toLowerCase().includes(needle))))
    .sort((a,b) => a.id.localeCompare(b.id) * (ascending ? 1 : -1))
  const providers = [...new Set([...channels.map(c => 'custom:'+c.id), ...all.flatMap(u => u.identities?.map(i=>i.provider) ?? []), provider])].filter(Boolean)
  const columns = ['Display name','Providers','Last sign in at','UID','Email','Phone','Provider type','Created at']
  const widths = [160,240,260,280,300,150,140,260]
  const shown = columns.filter(c => !hidden.includes(c))
  const empty = users.isError ? users.error.message : users.isPending ? 'Loading users…' :
    needle || provider ? 'No matching users on this page.' : 'No users found'
  return <main className="page auth-page auth-users-page">
    <header className="auth-users-heading"><h1>Users</h1></header>
    <div className="auth-users-toolbar flex-wrap py-2">
      <div className="auth-users-search">
        <Search aria-hidden="true" />
        <select className="auth-users-search-type" aria-label="Search field" value={field} onChange={e=>{setField(e.target.value);setProvider('');setSearch('')}}>
          <option value="email">Email address</option><option value="name">Display name</option><option value="all">All fields</option><option value="provider">Provider</option><option value="phone">Phone</option><option value="id">UID</option>
        </select>
        {field==='provider' ? <select className="min-w-0 flex-1 bg-transparent px-2 text-xs" aria-label="Filter identities on this page" value={provider} onChange={e=>setProvider(e.target.value)}>
        <option value="">All providers</option>
        {providers.map(p=><option key={p} value={p}>{display(p)}</option>)}
      </select> : <Input aria-label="Search users on this page" value={search} onChange={e=>setSearch(e.target.value)} placeholder={field==='all'?'Search this page':'Search by '+(field==='id'?'UID':field)} />}
      </div>
      <span className="auth-users-toolbar-divider" />
      <DropdownMenu>
        <DropdownMenuTrigger render={<button type="button" className="auth-users-columns" />}>Columns: {shown[0]}{shown.length>1 ? ' and '+(shown.length-1)+' other'+(shown.length===2?'':'s') : ''}<ChevronDown /></DropdownMenuTrigger>
        <DropdownMenuContent align="start">{columns.map(c=><DropdownMenuItem key={c} disabled={shown.length===1 && shown.includes(c)} onClick={()=>setHidden(hidden.includes(c) ? hidden.filter(x=>x!==c) : [...hidden,c])}><Check className={hidden.includes(c)?'invisible':''} />{c}</DropdownMenuItem>)}
          <DropdownMenuItem onClick={()=>setAudit(true)}><History />Login audit</DropdownMenuItem>
        </DropdownMenuContent>
      </DropdownMenu>
      <button type="button" className="auth-users-sorted" onClick={()=>setAscending(!ascending)} title="Sort this page by UID"><ArrowDownNarrowWide className={ascending?'':'rotate-180'} />Sorted by user ID</button>
      <span className="auth-users-toolbar-spacer" />
      {selected.length>0 && <CopyButton label="selected UIDs" value={selected.join('\n')} />}
      <Button variant="outline" size="icon" disabled={users.isFetching} aria-label="Refresh users" className="auth-users-refresh" onClick={()=>users.refetch()}><RefreshCw className={users.isFetching?'animate-spin':''} /></Button>
      <DropdownMenu>
        <DropdownMenuTrigger render={<Button type="button" className="auth-users-add" />}>Add user <ChevronDown /></DropdownMenuTrigger>
        <DropdownMenuContent align="end" sideOffset={8} className="auth-add-user-menu">
          <DropdownMenuItem onClick={()=>setAction('invite')}><Mail />Send invitation</DropdownMenuItem>
          <DropdownMenuItem onClick={()=>setAction('create')}><UserPlus />Create new user</DropdownMenuItem>
        </DropdownMenuContent>
      </DropdownMenu>
    </div>
    <section className="auth-users-table-card">
      <div className="auth-users-table-wrap">
        <table className="auth-users-table" style={{minWidth:95+columns.reduce((n,c,i)=>n+(hidden.includes(c)?0:widths[i]),0)}}>
          <colgroup><col style={{width:95}} />{columns.map((c,i)=>!hidden.includes(c) && <col key={c} style={{width:widths[i]}} />)}</colgroup>
          <thead><tr><th aria-label="Avatar" />{shown.map(c=><th key={c}>{c}</th>)}</tr></thead>
          <tbody>{!visible.length || users.isError ? <tr><td colSpan={shown.length+1} className="auth-users-empty" role={users.isError?'alert':'status'}>{empty}</td></tr> : visible.map(user=>{
            const name = displayName(user)
            const avatar = avatarURL(user)
            const ids=user.identities ?? []
            const linked = [...new Set(ids.map(i=>i.provider))].sort()
            if (!linked.length && user.email) linked.push('email')
            const cells=[
              <span title={name}>{name || '—'}</span>,
              <div className="flex items-center gap-1" title={ids.map(i=>display(i.provider)+(i.last_sign_in_at?' · '+dateLabel(i.last_sign_in_at):'')).join('\n')}>
                <span className="flex -space-x-2" aria-hidden="true">{linked.map(id=><span key={id} className={'auth-provider-icon auth-provider-'+id.replace(':','-')}>{id==='email'?<Mail />:display(id).slice(0,1)}</span>)}</span>
                <span className="truncate">{linked.map(display).join(', ') || '—'}</span>
              </div>,
              dateLabel(user.last_sign_in_at),
              <div className="group relative"><code className="font-sans">{user.id}</code><span className="absolute right-0 top-0 opacity-0 bg-background group-hover:opacity-100 group-focus-within:opacity-100"><CopyButton label="user ID" value={user.id} /></span></div>,
              user.email || '—',user.phone || '—',
              ids.some(i=>!['email','phone'].includes(i.provider))?'Social':'—',dateLabel(user.created_at)]
            return <tr key={user.id} className="hover:bg-muted/40" aria-selected={selected.includes(user.id)}>
              <td><div className="auth-users-select"><Checkbox aria-label={'Select '+user.id} checked={selected.includes(user.id)} onCheckedChange={checked=>setSelected(checked?[...selected,user.id]:selected.filter(id=>id!==user.id))} /><UserAvatar key={avatar} name={name} src={avatar} /></div></td>
              {columns.map((c,i)=>!hidden.includes(c) && <td key={c} className="truncate">{cells[i]}</td>)}
            </tr>
          })}</tbody>
        </table>
      </div>
      {(page>1 || all.length>=100) && <footer className="flex items-center gap-3">
        {!users.isError && !users.isPending && <span>{page===1 && all.length<100 && !needle && !provider ? 'Total: ' : 'On this page: '}{visible.length} {visible.length===1?'user':'users'}</span>}
        {(page>1 || all.length>=100) && <><button className="ml-auto" disabled={page===1 || users.isFetching} onClick={()=>{setSelected([]);setPage(page-1)}}>Previous</button>Page {page}<button disabled={all.length<100 || users.isFetching} onClick={()=>{setSelected([]);setPage(page+1)}}>Next</button></>}
      </footer>}
    </section>
    <Sheet open={audit} onOpenChange={setAudit}><SheetContent aria-describedby={undefined} className="overflow-y-auto sm:max-w-2xl">
      <SheetHeader><SheetTitle>Login audit</SheetTitle></SheetHeader>
      <div className="grid gap-4 px-5">
        {!project.startsWith('ha.k3s-') && <LoginTrends project={project.startsWith('ha.') ? project.slice(3) : project} ha={project.startsWith('ha.')} />}
        <LoginReport />
      </div>
    </SheetContent></Sheet>
    {action === 'invite' && <InviteUserDialog open onOpenChange={close} pending={add.isPending} onInvite={email => add.mutate({email})} />}
    {action === 'create' && <CreateUserDialog open onOpenChange={close} pending={add.isPending} onCreate={input => add.mutate(input)} />}
  </main>
}

function InviteUserDialog({ open, onOpenChange, pending, onInvite }: { open: boolean; onOpenChange: (open: boolean) => void; pending: boolean; onInvite: (email: string) => void }) {
  const [email, setEmail] = useState('')
  return <AlertDialog open={open} onOpenChange={onOpenChange}>
    <AlertDialogContent className="auth-user-dialog auth-invite-dialog sm:max-w-[24rem]" aria-describedby={undefined}>
      <AlertDialogHeader className="auth-user-dialog-header"><AlertDialogTitle>Invite a new user</AlertDialogTitle><AlertDialogCancel variant="ghost" size="icon" className="auth-user-dialog-close" aria-label="Close"><X /></AlertDialogCancel></AlertDialogHeader>
      <form className="auth-invite-form" onSubmit={(event) => { event.preventDefault(); onInvite(email) }}>
        <label className="auth-user-field">User email<Input value={email} onChange={(event) => setEmail(event.target.value)} type="email" autoFocus required /></label>
        <AlertDialogFooter><AlertDialogCancel>Cancel</AlertDialogCancel><Button type="submit" disabled={pending}>{pending ? 'Inviting…' : 'Invite user'}</Button></AlertDialogFooter>
      </form>
    </AlertDialogContent>
  </AlertDialog>
}

function CreateUserDialog({ open, onOpenChange, pending, onCreate }: { open: boolean; onOpenChange: (open: boolean) => void; pending: boolean; onCreate: (input: CreateUserInput) => void }) {
  const [email, setEmail] = useState('')
  const [password, setPassword] = useState('')
  const [emailConfirm, setEmailConfirm] = useState(false)
  return <AlertDialog open={open} onOpenChange={onOpenChange}>
    <AlertDialogContent className="auth-user-dialog auth-create-dialog sm:max-w-[24rem]" aria-describedby={undefined}>
      <AlertDialogHeader className="auth-user-dialog-header"><AlertDialogTitle>Create a new user</AlertDialogTitle><AlertDialogCancel variant="ghost" size="icon" className="auth-user-dialog-close" aria-label="Close"><X /></AlertDialogCancel></AlertDialogHeader>
      <form className="auth-create-user-form" onSubmit={(event) => { event.preventDefault(); onCreate({ email, password, email_confirm: emailConfirm }) }}>
        <label className="auth-user-field">Email address<span className="auth-user-input"><Mail /><Input value={email} onChange={(event) => setEmail(event.target.value)} type="email" placeholder="user@example.com" autoFocus required /></span></label>
        <label className="auth-user-field">User Password<span className="auth-user-input"><LockKeyhole /><Input value={password} onChange={(event) => setPassword(event.target.value)} type="password" required minLength={6} /></span></label>
        <label className="auth-auto-confirm"><Checkbox checked={emailConfirm} onCheckedChange={setEmailConfirm} />Auto confirm user?</label>
        <p className="muted">Auto confirmation marks this email as verified without proof of ownership.</p>
        <Button type="submit" className="w-full" size="lg" disabled={pending}>{pending ? 'Creating…' : 'Create user'}</Button>
      </form>
    </AlertDialogContent>
  </AlertDialog>
}
