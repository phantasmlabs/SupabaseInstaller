import { apiFetch } from '@/api/client'
import type { FunctionLogLevel, FunctionLogPage, FunctionLogRecord } from '@/api/types'

export const maxRetainedLogs = 2_000
const maxNewerPagesPerCycle = 5

export function makeLogURL(base: string, values: Record<string, string>) {
  const params = new URLSearchParams()
  for (const [key, value] of Object.entries(values)) if (value) params.set(key, value)
  return `${base}?${params.toString()}`
}

export async function fetchLogCycle(base: string, level: FunctionLogLevel | '', search: string, after: string, signal: AbortSignal) {
  let cursor = after
  let olderCursor = ''
  let logs: FunctionLogRecord[] = []
  let latestPage: FunctionLogPage | undefined
  const requested = new Set<string>()
  for (let pageNumber = 0; pageNumber < (after ? maxNewerPagesPerCycle : 1); pageNumber += 1) {
    requested.add(cursor)
    const page = await apiFetch<FunctionLogPage>(makeLogURL(base, { limit: '200', level, search, after: cursor }), { signal })
    const canAdvance = Boolean(page.newerCursor) && !requested.has(page.newerCursor)
    if (canAdvance) cursor = page.newerCursor
    olderCursor ||= page.olderCursor
    logs = mergeLogs(logs, page.logs)
    latestPage = { ...page, hasMoreNewer: page.hasMoreNewer && canAdvance }
    if (!latestPage.hasMoreNewer) break
  }
  if (!latestPage) throw new Error('Function log query returned no page')
  return { ...latestPage, logs, olderCursor, newerCursor: cursor }
}

export function mergeLogs(current: FunctionLogRecord[], incoming: FunctionLogRecord[]) {
  if (incoming.length === 0) return current

  // The retained window is already sorted. Only incoming records need an index
  // and a sort. Skipping replaced IDs lets edits move anywhere in the window.
  const replacements = new Map<string, FunctionLogRecord>()
  for (const record of incoming) replacements.set(record.id, record)
  const updates = Array.from(replacements.values()).sort(compareLogsNewestFirst)
  const limit = Math.min(maxRetainedLogs, current.length + updates.length)
  const merged = new Array<FunctionLogRecord>(limit)
  let size = 0
  let nextUpdate = 0

  for (const record of current) {
    if (replacements.has(record.id)) continue
    while (nextUpdate < updates.length && compareLogsNewestFirst(updates[nextUpdate], record) < 0) {
      merged[size++] = updates[nextUpdate++]
      if (size === limit) return merged
    }
    merged[size++] = record
    if (size === limit) return merged
  }

  while (nextUpdate < updates.length && size < limit) {
    merged[size++] = updates[nextUpdate++]
  }
  merged.length = size
  return merged
}

function compareLogsNewestFirst(a: FunctionLogRecord, b: FunctionLogRecord) {
  const timestampOrder = a.timestamp === b.timestamp ? 0 : compareRFC3339Nanoseconds(b.timestamp, a.timestamp)
  return timestampOrder || b.id.localeCompare(a.id)
}

function compareRFC3339Nanoseconds(a: string, b: string) {
  const parsedA = parseUTCNanoseconds(a)
  const parsedB = parseUTCNanoseconds(b)
  if (parsedA && parsedB) return parsedA.seconds - parsedB.seconds || parsedA.fraction.localeCompare(parsedB.fraction)
  return Date.parse(a) - Date.parse(b) || a.localeCompare(b)
}

function parseUTCNanoseconds(value: string) {
  const match = /^(\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d)(?:\.(\d{1,9}))?Z$/.exec(value)
  if (!match) return null
  const seconds = Date.parse(`${match[1]}Z`) / 1000
  if (!Number.isFinite(seconds)) return null
  return { seconds, fraction: (match[2] ?? '').padEnd(9, '0') }
}

export function limitUTF8(value: string, maxBytes: number) {
  let result = ''
  let bytes = 0
  for (const character of value) {
    if (bytes === maxBytes) break
    const unit = character.charCodeAt(0)
    const size = character.length === 2 ? 4 : unit <= 0x7f ? 1 : unit <= 0x7ff ? 2 : 3
    if (bytes + size > maxBytes) continue
    result += character
    bytes += size
  }
  return result
}
