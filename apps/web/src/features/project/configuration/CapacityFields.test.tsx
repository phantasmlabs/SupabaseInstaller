import { fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { defaultConfiguration } from '../../projects/projectSchema'
import { DatabaseSection } from './DatabaseSection'
import { capacityBudget, capacityIssues, capacitySchema, defaultCapacity } from './capacity'
import { affectedServices, dirtyLabels } from './types'

afterEach(() => { vi.unstubAllGlobals() })

function setup(enabled = false) {
  vi.stubGlobal('PointerEvent', MouseEvent)
  const cfg = defaultConfiguration('FULL')
  if (enabled) cfg.database.capacity = defaultCapacity()
  const onSave = vi.fn()
  render(<DatabaseSection {...cfg} revision={1} initial={cfg.database} onSave={onSave} onRotate={vi.fn()} />)
  return { cfg, onSave, user: userEvent.setup(), toggle: screen.getByRole('switch', { name: 'Custom project capacity' }) }
}

it('previews overlap and saves only when at least one connection remains', async () => {
  const { user, toggle, onSave } = setup()
  expect(toggle).not.toBeChecked()
  await user.click(toggle)
  const group = within(screen.getByRole('group', { name: 'PostgREST' }))
  fireEvent.change(group.getByLabelText('Extra during rollout'), { target: { value: '10' } })
  expect(screen.getByRole('status')).toHaveTextContent('100 rollout')
  await user.click(screen.getByText('Save Database'))
  expect(onSave).not.toHaveBeenCalled()
  fireEvent.change(screen.getByLabelText('Maximum connections'), { target: { value: '250' } })
  await user.click(screen.getByText('Save Database'))
  await waitFor(() => expect(onSave).toHaveBeenCalledOnce())
  expect(onSave.mock.calls[0][0].value.capacity.rest.surge).toBe(10)
})

it('clears an existing capacity when saving the legacy profile', async () => {
  const { user, toggle, onSave } = setup(true)
  await user.click(toggle)
  await user.click(screen.getByText('Save Database'))
  await waitFor(() => expect(onSave).toHaveBeenCalledOnce())
  const { value, dirty } = onSave.mock.calls[0][0]
  expect(JSON.parse(JSON.stringify(value))).not.toHaveProperty('capacity')
  expect(dirtyLabels(dirty).length).toBeGreaterThan(0)
})

it('counts enabled pools, overlap and external client limits independently', () => {
  const cfg = defaultConfiguration('FULL')
  const cap = defaultCapacity()
  cfg.services.storage = false
  cfg.services.supavisor = true
  cap.storage.pool = 5000
  cap.supavisor.surge = 1
  const budget = capacityBudget(cap, 100, cfg)
  expect(budget.overlap).toBe(cfg.pooler.poolSize * 2 + (cfg.pooler.internalDbPoolSize ?? 5))
  expect(budget.steady).toBeLessThan(5000)
  expect(capacityIssues(cap, budget.required, cfg)).toHaveLength(1)
  expect(capacityIssues(cap, budget.required + 1, cfg)).toEqual([])
  cap.externalClients = cfg.pooler.maxClientConnections + 1
  expect(capacityIssues(cap, budget.required + 1, cfg)).toHaveLength(1)
  cap.rest.cpuMillis = 9
  cap.rest.memoryMiB = 5
  expect(capacitySchema.safeParse(cap).error?.issues).toHaveLength(2)
  expect(affectedServices('database', {}, { ...cfg.database, capacity: cap }, cfg.services, cfg.database)).toEqual(['PostgREST', 'Auth'])
})
