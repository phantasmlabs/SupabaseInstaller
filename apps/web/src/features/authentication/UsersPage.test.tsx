import { LoginTrends, LocalReport, TrendChart } from './LoginTrends'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { fireEvent, render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter, Routes, Route } from 'react-router-dom'
import { UsersPage } from './UsersPage'
import { SocialActivity } from './SocialActivity'

it('shows email-less identities and filters on the current project page', async () => {
  const user = userEvent.setup()
  vi.stubGlobal('fetch', vi.fn(async (url: string) => {
    if (url === '/api/projects/bee/auth/login-report') return Response.json({days:[]})
    expect(url).toBe('/api/projects/bee/auth/users?page=1')
    return Response.json({ users: [
      { id: 'alice', email: '', identities: [{ provider: 'custom:wechat' }] },
      { id: 'bob', email: 'bob@example.test', identities: [{ provider: 'email' }, { provider: 'custom:taobao' }] },
    ] })
  }))
  render(<QueryClientProvider client={new QueryClient()}><MemoryRouter initialEntries={['/bee']}>
    <Routes><Route path="/:projectId" element={<UsersPage />} /></Routes>
  </MemoryRouter></QueryClientProvider>)
  expect(await screen.findByText('alice')).toBeVisible()
  expect(screen.getByRole('columnheader', { name: 'UID' })).toBeVisible()
  await user.click(screen.getByRole('button', { name: 'Add user' }))
  expect(await screen.findByRole('menuitem', { name: 'Send invitation' })).toBeVisible()
  expect(screen.getByRole('menuitem', { name: 'Create new user' })).toBeVisible()
  await user.keyboard('{Escape}')
  expect(screen.getByText('bob@example.test')).toBeVisible()
  expect(screen.getAllByRole('columnheader').map(h=>h.textContent)).toEqual(['','Display name','Providers','Last sign in at','UID','Email'])
  expect(screen.getByPlaceholderText('Search by email')).toBeVisible()
  await user.selectOptions(screen.getByLabelText('Search field'), 'provider')
  await user.selectOptions(screen.getByLabelText('Filter identities on this page'), 'custom:wechat')
  expect(screen.queryByText('bob')).toBeNull()
  await user.selectOptions(screen.getByLabelText('Search field'), 'email')
  await user.type(screen.getByRole('textbox'), 'wrong')
  expect(screen.getByText('No matching users on this page.')).toBeVisible()
})

it('shows social profiles, filters names and falls back when a CDN image expires', async () => {
  const user = userEvent.setup()
  const avatar = 'https://p3.douyinpic.com/aweme/avatar.jpeg?expire=123&sign=abc'
  vi.stubGlobal('fetch', vi.fn(async () => Response.json({ users: [
    { id: 'a', identities: [{ provider: 'custom:douyin' }], user_metadata: { nickname: '小雨', display_name: ' ', avatar_url: avatar } },
    { id: 'b', identities: [], user_metadata: { full_name: 'Lee', picture: 'https://wx.qlogo.cn/avatar' } },
    { id: 'c', identities: [], user_metadata: { name: 'Sam', avatar_url: 'https://douyinpic.com.untrusted.test/a' } },
    { id: 'd', identities: [], user_metadata: { name: {}, nickname: 'Amy', picture: 'javascript:alert(1)' } },
  ] })))
  const { container } = render(<QueryClientProvider client={new QueryClient()}><MemoryRouter initialEntries={['/bee']}>
    <Routes><Route path="/:projectId" element={<UsersPage />} /></Routes>
  </MemoryRouter></QueryClientProvider>)
  const row = (await screen.findByText('小雨')).closest('tr')!
  expect(row).toHaveTextContent('Douyin')
  const image = row.querySelector('img')!
  expect(image).toHaveAttribute('src', avatar)
  expect(image).toHaveAttribute('referrerpolicy', 'no-referrer')
  expect(container.querySelectorAll('img')).toHaveLength(2)
  expect(screen.getByText('Lee').closest('tr')!.querySelector('img')).toHaveAttribute('src', 'https://wx.qlogo.cn/avatar')
  expect(screen.getByText('Amy')).toBeVisible()
  fireEvent.error(image)
  expect(row.querySelector('img')).toBeNull()
  expect(row.querySelector('.auth-user-avatar')).toHaveTextContent('小')
  await user.selectOptions(screen.getByLabelText('Search field'), 'name')
  await user.type(screen.getByRole('textbox'), '小雨')
  expect(screen.queryByText('Lee')).toBeNull()
  expect(screen.getByText('小雨')).toBeVisible()
})

it('keeps token and userinfo events out of the callback success ratio', async () => {
  const event = { at: '2026-12-15T00:00:00Z', stage: '/callback', result: 'ok', elapsedMs: 7 }
  render(<SocialActivity events={[event, {...event,result:'denied'}, {...event,stage:'/userinfo'}, {...event,stage:'/token'}]} />)
  await userEvent.click(screen.getByText(/50% callback success/))
  expect(screen.getByText('1 accepted · 1 unsuccessful · 1 identity responses')).toBeVisible()
})

it('filters UTC totals without adding distinct users across providers', async () => {
  const user = userEvent.setup()
  const today = { day_utc: new Date().toISOString().slice(0,10), provider:'custom:wechat', logins:3, unique_users:2, recorded_links:0, recorded_unlinks:1 }
  render(<TrendChart rows={[today, {...today, provider:'custom:taobao',logins:2},
    {...today, day_utc:new Date(Date.now()-10*86400000).toISOString().slice(0,10), logins:8}]} />)
  expect(screen.getByLabelText(today.day_utc+' · 5 logins')).toBeVisible()
  await user.selectOptions(screen.getByLabelText('Report provider'),'custom:wechat')
  expect(screen.getByLabelText(today.day_utc+' · 3 logins')).toBeVisible()
  await user.selectOptions(screen.getByLabelText('Report period'),'30')
  expect(screen.getByLabelText('Total attributed logins')).toHaveTextContent('11')
  expect(screen.getAllByRole('listitem')).toHaveLength(30)
})

it('accepts aggregate HA rows locally and discards unexpected payloads', async () => {
  const user = userEvent.setup()
  const row = { day_utc: new Date().toISOString().slice(0,10), provider:'custom:weibo', logins:4, unique_users:3, recorded_links:0, recorded_unlinks:1 }
  render(<LocalReport />)
  await user.click(screen.getByLabelText('Audit totals JSON'))
  await user.paste(JSON.stringify([row]))
  expect(screen.getByLabelText('Total attributed logins')).toHaveTextContent('4')
  await user.paste(JSON.stringify([{...row, email:'unexpected'}]))
  expect(screen.getByRole('alert')).toBeVisible()
  expect(screen.queryByLabelText('Total attributed logins')).toBeNull()
  expect(screen.getByLabelText('Audit totals JSON')).toHaveValue('')
})

it('loads the bound HA report and marks a failed refresh unavailable', async () => {
  const user = userEvent.setup()
  const fetchReport = vi.fn()
    .mockResolvedValueOnce(Response.json({ days: [{
      day_utc: new Date().toISOString().slice(0, 10), provider: 'custom:wechat',
      logins: 13, unique_users: 5, recorded_links: 0, recorded_unlinks: 0,
    }] }))
    .mockResolvedValueOnce(Response.json({}, { status: 503 }))
  vi.stubGlobal('fetch', fetchReport)
  render(<QueryClientProvider client={new QueryClient()}><LoginTrends project="ha-one" ha /></QueryClientProvider>)
  expect(await screen.findByLabelText('Total attributed logins')).toHaveTextContent('13')
  expect(fetchReport.mock.calls[0][0]).toBe('/api/ha/servers/ha-one/auth/login-report')
  await user.click(screen.getByRole('button', { name: 'Refresh report' }))
  expect(await screen.findByText(/Report unavailable.*node agent versions/)).toBeVisible()
  expect(screen.queryByLabelText('Total attributed logins')).toBeNull()
})
