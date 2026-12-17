import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { ClusterBackupPolicy } from './ClusterBackupPolicy'
import { json } from './haTestFixtures'
import * as downloads from './PlanDetails'

const id = 'a'.repeat(32)
const systemId = '18446744073709551615'
const receipt = (revision: number, timeUTC: string, enabled: boolean) => ({
  serverId: id, revision, timeUTC, systemId, enabled, identity: 'SYSTEM_ID=' + systemId + '\n',
  timerDropIn: '[Timer]\nOnCalendar=\nOnCalendar=*-*-* ' + timeUTC + ':00 UTC\n',
})

it.each(['saved', 'conflict', 'wrong server'])('handles a %s backup policy response', async mode => {
  const user = userEvent.setup()
  const download = vi.spyOn(downloads, 'downloadJSON').mockImplementation(() => {})
  const request = vi.fn(async (url: string, init?: RequestInit) => {
    if (url === '/api/ha/servers') return json({ servers: [{ id, allocationId: id, slug: 'bee', state: 'prepared' }] })
    if (init?.method !== 'PUT') return json(receipt(0, '02:00', false))
    if (mode === 'conflict') return json({ error: { message: 'Conflict' } }, 409)
    return json({ ...receipt(1, '03:15', true), serverId: mode === 'saved' ? id : 'b'.repeat(32), extra: 'ignored' })
  })
  vi.stubGlobal('fetch', request)
  render(<QueryClientProvider client={new QueryClient()}><ClusterBackupPolicy /></QueryClientProvider>)
  await user.selectOptions(await screen.findByLabelText('Private cluster'), id)
  await user.click(await screen.findByLabelText('Enable daily backup'))
  fireEvent.change(screen.getByLabelText('Start time (UTC)'), { target: { value: '03:15' } })
  const exportButton = screen.getByRole('button', { name: 'Download policy' })
  expect(exportButton).toBeDisabled()
  await user.click(screen.getByRole('button', { name: 'Save policy' }))
  const [url, init] = request.mock.calls.at(-1)!
  expect(url).toBe('/api/ha/servers/' + id + '/backup-policy')
  expect(JSON.parse(String(init?.body))).toEqual({ systemId, revision: 0, timeUTC: '03:15', enabled: true })
  if (mode === 'saved') {
    await waitFor(() => expect(exportButton).toBeEnabled())
    await user.click(exportButton)
    expect(download).toHaveBeenCalledWith(receipt(1, '03:15', true), 'backup-' + id + '-r1.json')
  } else {
    await screen.findByText(/Reload before editing/)
    expect(exportButton).toBeDisabled()
  }
  download.mockRestore()
})
