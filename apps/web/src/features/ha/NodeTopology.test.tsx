import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { NodeTopology } from './NodeTopology'

it('uses exact database identities and exposes scheduling on selection', async () => {
  const user = userEvent.setup()
  render(<NodeTopology name="Shop" nodes={[
    { name: 'node-a', detail: 'Control plane', ready: true, extra: 'Scheduling enabled' },
    { name: 'node-b', detail: 'Worker', ready: false, extra: 'Scheduling paused' },
  ]} database={{ pool: 'pg', primary: 'node-aa', replicas: ['node-b'], phase: 'stable', failures: 0 }} />)
  expect(screen.queryByText('Primary')).toBeNull()
  const node = screen.getByRole('button', { name: /node-b.*Not ready.*Standby/ })
  await user.click(node)
  expect(screen.getByRole('status')).toHaveTextContent('Scheduling paused')
  await user.click(screen.getByRole('button', { name: 'Close node details' }))
  expect(node).toHaveAttribute('aria-pressed', 'false')
})

it('keeps missing heartbeats distinct from offline nodes', () => {
  render(<NodeTopology name="Project" nodes={[{ name: 'a', detail: 'zone', extra: 'Planned' }]} heartbeat />)
  expect(screen.getByRole('button')).toHaveTextContent('Unknown')
})

it('links only database members and reports service counts on their own node', () => {
  const nodes = ['a', 'b', 'c'].map(name => ({ name, detail: 'Worker', extra: '', workloads:
    name === 'b' ? [{role: 'rest', running: 2, ready: 1}] : [] }))
  const { rerender } = render(<NodeTopology name="Shop" nodes={nodes} database={{primary:'a', replicas:['b']}} />)
  expect(screen.getByRole('img', { name: 'a replicates to b' })).toBeVisible()
  expect(screen.getAllByRole('img')).toHaveLength(1)
  expect(screen.getByRole('button', {name: /Standby/})).toHaveTextContent('REST API × 2 · 1/2 ready')
  rerender(<NodeTopology name="Shop" nodes={nodes} database={{primary:'b', replicas:['a']}} />)
  expect(screen.getByRole('img', { name: 'b replicates to a' })).toBeVisible()
})
