import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter, Route, Routes } from 'react-router-dom'
import { ClusterStoragePage } from './ClusterStoragePage'

it('addresses files in the selected project and uploads only after confirmation', async () => {
  const user = userEvent.setup()
  const root = '/api/projects/ha.k3s-test/storage'
  const fetcher = vi.fn(async (path: string, options: RequestInit) => {
    if (options.method === 'POST') return Response.json({ uploaded: true })
    return Response.json(path === root ? [{id:'lab', name:'lab'}] : [{id:'1', name:'one file.txt'}])
  })
  vi.stubGlobal('fetch',fetcher)
  const client = new QueryClient()
  render(<QueryClientProvider client={client}><MemoryRouter initialEntries={['/projects/ha.k3s-test/storage']}>
    <Routes><Route path="/projects/:projectId/storage" element={<ClusterStoragePage />} /></Routes>
  </MemoryRouter></QueryClientProvider>)
  expect(await screen.findByRole('link',{name:'Download'})).toHaveAttribute('href',root + '/lab/one%20file.txt')
  await user.upload(screen.getByLabelText('Choose file'),new File(['ok'],'upload.txt'))
  expect(fetcher.mock.calls.some(([,opts]) => opts.method === 'POST')).toBe(false)
  await user.click(screen.getByRole('button',{name:'Upload'}))
  expect(await screen.findByRole('status')).toHaveTextContent('File uploaded')
  expect(fetcher).toHaveBeenCalledWith(root + '/lab/upload.txt',expect.objectContaining({method:'POST',body:expect.any(FormData)}))
  client.clear()
})
