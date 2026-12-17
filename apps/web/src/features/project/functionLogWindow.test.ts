// @vitest-environment node
import type { FunctionLogPage, FunctionLogRecord } from '@/api/types'
import { fetchLogCycle, limitUTF8, maxRetainedLogs, mergeLogs } from './functionLogWindow'

function record(id: string, nanosecond: number): FunctionLogRecord {
  const fraction = String(nanosecond).padStart(9, '0').replace(/0+$/, '')
  const timestamp = `2026-09-04T12:00:00${fraction ? `.${fraction}` : ''}Z`
  return {
    id, timestamp, ingestedAt: timestamp, message: id, truncated: false,
    projectId: 'bee', functionName: 'demo', eventType: 'Log', level: 'info', executionId: 'exec',
  }
}

it('retains the newest unique records regardless of how immutable events arrive in pages', () => {
  for (const seed of [1, 17, 34, 91, 321, 1973, 65521]) {
    const records = Array.from({ length: 2_117 }, (_, index) => ({
      index,
      time: (index * seed) % 109,
    }))
    const received = records.map(({ index, time }) => record(index.toString(16).padStart(4, '0'), time))
    const expected = records.sort((a, b) => b.time - a.time || b.index - a.index)
      .slice(0, maxRetainedLogs).map(({ index }) => received[index])

    for (const size of [37, 200, 997]) {
      let window: FunctionLogRecord[] = []
      for (let offset = 0; offset < received.length; offset += size) {
        window = mergeLogs(window, received.slice(Math.max(0, offset - 7), offset + size))
        expect(window.length).toBeLessThanOrEqual(maxRetainedLogs)
      }
      expect(window).toEqual(expected)
      expect(mergeLogs(window, [])).toBe(window)
      expect(mergeLogs(window, received.slice(-10))).toEqual(window)
    }
  }
})

it('agrees with TextEncoder for mixed Unicode and every small byte budget', () => {
  const encoder = new TextEncoder()
  const alphabet = ['a', 'é', '界', '🔥', '\ud800', '\udc00']
  for (const first of alphabet) {
    for (const second of alphabet) {
      for (const third of alphabet) {
        const input = first + second + third
        for (let budget = 0; budget <= 12; budget++) {
          let expected = ''
          let remaining = budget
          for (const character of input) {
            const width = encoder.encode(character).length
            if (width > remaining) continue
            expected += character
            remaining -= width
          }
          const limited = limitUTF8(input, budget)
          expect(limited).toBe(expected)
          expect(encoder.encode(limited).length).toBeLessThanOrEqual(budget)
          expect(limitUTF8(limited, budget)).toBe(limited)
        }
      }
    }
  }
})

function page(logs: FunctionLogRecord[], newerCursor: string, hasMoreNewer: boolean): FunctionLogPage {
  return {
    logs, newerCursor, hasMoreNewer,
    olderCursor: logs[0]?.id ?? '',
    health: { status: 'healthy', dropped: 0, rejected: 0, detail: '' },
    serverTime: '2026-09-04T12:00:00Z',
  }
}

it('drains contiguous pages across cycles without skips and enforces the request budget', async () => {
  for (const pageCount of [1, 2, 4, 5, 6, 9, 10, 11]) {
    let calls = 0
    const controller = new AbortController()
    vi.stubGlobal('fetch', async (input: string, init: RequestInit) => {
      const query = new URL(input, 'https://example.test').searchParams
      expect(query.get('after')).toBe(String(calls))
      expect(query.get('search')).toBe('event & 雪')
      expect(query.get('level')).toBe('info')
      expect(init.signal).toBe(controller.signal)
      calls++
      return Response.json(page([record(String(calls), calls)], String(calls), calls < pageCount))
    })

    let cursor = '0'
    let history: FunctionLogRecord[] = []
    do {
      const previousCalls = calls
      const result = await fetchLogCycle('/logs', 'info', 'event & 雪', cursor, controller.signal)
      expect(calls - previousCalls).toBe(Math.min(5, pageCount - previousCalls))
      expect(result.olderCursor).toBe(String(previousCalls + 1))
      expect(result.hasMoreNewer).toBe(calls < pageCount)
      expect(result.newerCursor).toBe(String(calls))
      history = mergeLogs(history, result.logs)
      cursor = result.newerCursor
    } while (calls < pageCount)

    expect(history.map((event) => Number(event.id))).toEqual(
      Array.from({ length: pageCount }, (_, index) => pageCount - index),
    )
  }
})

it.each(['', 'start', 'next'])('stops rapid polling on an unusable cursor %j', async (cursor) => {
  const fetcher = vi.fn()
    .mockResolvedValueOnce(Response.json(page([record('next', 1)], 'next', true)))
    .mockResolvedValueOnce(Response.json(page([], cursor, true)))
  vi.stubGlobal('fetch', fetcher)
  const result = await fetchLogCycle('/logs', '', '', 'start', new AbortController().signal)
  expect(result).toMatchObject({ newerCursor: 'next', hasMoreNewer: false, logs: [record('next', 1)] })
  expect(fetcher).toHaveBeenCalledTimes(2)
})

it('matches a full reference sort when duplicates replace retained records at different ranks', () => {
  for (const seed of [1, 3, 29, 117]) {
    const original = Array.from({ length: maxRetainedLogs }, (_, id) => ({ id, time: id * 10 }))
    const retained = [...original].reverse().map(({ id, time }) => record(id.toString(16).padStart(4, '0'), time))
    Object.freeze(retained)
    for (const batchSize of [1, 2, 17, 103, 321]) {
      const updates = Array.from({ length: batchSize }, (_, index) => ({
        id: (index * seed) % 31 + (index % 3 ? 0 : maxRetainedLogs),
        time: ((index + 1) * seed * 333) % 24_000,
      }))
      const incoming = updates.map(({ id, time }) => record(id.toString(16).padStart(4, '0'), time))
      Object.freeze(incoming)
      const latest = new Map([...original, ...updates].map((entry) => [entry.id, entry]))
      const expected = [...latest.values()].sort((a, b) => b.time - a.time || b.id - a.id)
        .slice(0, maxRetainedLogs)
        .map(({ id, time }) => record(id.toString(16).padStart(4, '0'), time))
      const merged = mergeLogs(retained, incoming)
      expect(merged).toEqual(expected)
      expect(merged).toHaveLength(maxRetainedLogs)
      expect(mergeLogs(merged, [])).toBe(merged)
    }
  }
})

it('normalizes out-of-order pages before merging them within a catch-up cycle', async () => {
  const first = page([record('02', 2), record('04', 4)], 'middle', true)
  const second = page([record('01', 1), record('03', 3)], 'end', false)
  vi.stubGlobal('fetch', vi.fn()
    .mockResolvedValueOnce(Response.json(first))
    .mockResolvedValueOnce(Response.json(second)))
  const combined = await fetchLogCycle('/logs', '', '', 'start', new AbortController().signal)
  expect(combined.logs.map((event) => event.id)).toEqual(['04', '03', '02', '01'])
})
