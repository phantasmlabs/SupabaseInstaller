import { act, renderHook } from '@testing-library/react'
import { afterEach, describe, expect, expectTypeOf, it, vi } from 'vitest'
import type { Project } from '../../../api/types'
import { useProjectIdentityAvailability } from './useProjectIdentityAvailability'

const project = (name: string, slug: string) => ({
  id: slug,
  name,
  slug,
} as Project)

afterEach(() => {
  vi.useRealTimers()
})

describe('useProjectIdentityAvailability', () => {
  it('reports independent name and slug conflicts after 400ms', async () => {
    vi.useFakeTimers()
    const projects = [project('Production API', 'production-api')]
    const { result } = renderHook(() =>
      useProjectIdentityAvailability(' Production API ', 'production-api', projects),
    )

    expect(result.current.name.status).toBe('checking')
    expect(result.current.slug.status).toBe('checking')

    act(() => {
      vi.advanceTimersByTime(400)
    })

    expect(result.current.name).toMatchObject({
      status: 'conflict',
      message: 'A server named “Production API” already exists',
    })
    expect(result.current.slug).toMatchObject({
      status: 'conflict',
      message: 'The slug “production-api” is already in use',
    })
  })

  it('reports a lookup error as unavailable, not a conflict', () => {
    const { result } = renderHook(() =>
      useProjectIdentityAvailability(
        'Production API',
        'production-api',
        undefined,
        new Error('offline'),
      ),
    )

    expect(result.current.name).toMatchObject({ status: 'unavailable' })
    expect(result.current.slug).toMatchObject({ status: 'unavailable' })
  })

  it('keeps valid identities checking while the project list is unresolved', () => {
    vi.useFakeTimers()
    const { result } = renderHook(() =>
      useProjectIdentityAvailability('Development API', 'development-api'),
    )

    act(() => {
      vi.advanceTimersByTime(400)
    })

    expect(result.current.name.status).toBe('checking')
    expect(result.current.slug.status).toBe('checking')
  })

  it('returns idle for empty or locally invalid identities', () => {
    const { result } = renderHook(() =>
      useProjectIdentityAvailability('   ', 'PRODUCTION-API', []),
    )

    expect(result.current.name.status).toBe('idle')
    expect(result.current.slug.status).toBe('idle')
  })

  it('reports independently available valid identities after 400ms', async () => {
    vi.useFakeTimers()
    const { result } = renderHook(() =>
      useProjectIdentityAvailability('Development API', 'development-api', [project('Production API', 'production-api')]),
    )

    act(() => {
      vi.advanceTimersByTime(400)
    })

    expect(result.current.name).toMatchObject({ status: 'available' })
    expect(result.current.slug).toMatchObject({ status: 'available' })
  })
})

it('keeps independent availability through lookup errors, replacement lists, and pending input changes', () => {
  vi.useFakeTimers()
  const saved = [project('Production API', 'production-api')]
  type Inputs = { name: string; slug: string; projects?: Project[]; error?: Error }
  const { result, rerender } = renderHook<ReturnType<typeof useProjectIdentityAvailability>, Inputs>(
    ({ name, slug, projects, error }) =>
      useProjectIdentityAvailability(name, slug, projects, error),
    { initialProps: { name: ' Production API ', slug: 'production-api', projects: undefined } },
  )

  for (const name of [' Production API ', 'New production', '']) {
    for (const slug of ['production-api', 'new-production', 'PRODUCTION-API']) {
      rerender({ name, slug, projects: undefined, error: new Error('offline') })
      expect(result.current.name.status).toBe(name ? 'unavailable' : 'idle')
      expect(result.current.slug.status).toBe(slug === 'PRODUCTION-API' ? 'idle' : 'unavailable')

      rerender({ name, slug, projects: [...saved] })
      act(() => vi.advanceTimersByTime(399))
      rerender({ name, slug, projects: [...saved] })
      act(() => vi.advanceTimersByTime(1))
      expect(result.current.name.status).toBe(!name ? 'idle' : name.trim() === 'Production API' ? 'conflict' : 'available')
      expect(result.current.slug.status).toBe(slug === 'PRODUCTION-API' ? 'idle' : slug === 'production-api' ? 'conflict' : 'available')

      if (name) {
        rerender({ name: 'Waiting name', slug, projects: saved })
        act(() => vi.advanceTimersByTime(300))
        rerender({ name: 'Production API', slug, projects: saved })
        act(() => vi.advanceTimersByTime(100))
        expect(result.current.name.status).toBe('checking')
        act(() => vi.advanceTimersByTime(300))
        expect(result.current.name.status).toBe('conflict')
      }
    }
  }
})

it('keeps both identity results restricted to the same finite availability type', () => {
  type Status = 'idle' | 'checking' | 'available' | 'conflict' | 'unavailable'
  expectTypeOf<ReturnType<typeof useProjectIdentityAvailability>['name']['status']>().toEqualTypeOf<Status>()
  expectTypeOf<ReturnType<typeof useProjectIdentityAvailability>['slug']['status']>().toEqualTypeOf<Status>()
})
