import { useState } from 'react'
import { apiFetch } from '@/api/client'
import { Button } from '@/components/ui/button'
import type { HAApp } from './types'

type Counts = { lines: number; errors: number; warnings: number }
type Row = { appId: string; nodeId: string; seat: string; repeated?: number; counts?: { truncated?: boolean; rest: Counts; functions: Counts } }

function summary(c: Counts, replicas: number) {
  if (![c.lines, c.errors, c.warnings].every(n => Number.isInteger(n) && n >= 0) ||
    c.lines > replicas * 50 || c.errors + c.warnings > c.lines) throw new Error('Invalid log counts')
  return c.lines + ' lines, ' + c.errors + ' errors, ' + c.warnings + ' warnings'
}

export function AppLogSummary({ apps, disabled }: { apps: HAApp[]; disabled: boolean }) {
  const [pending, setPending] = useState(false)
  const [lines, setLines] = useState<string[]>([])
  async function read() {
    setPending(true)
    setLines([])
    try {
      const { seats } = await apiFetch<{ seats: Row[] }>('/api/ha/servers/' + apps[0].serverId + '/app-logs')
      if (seats.length !== apps.length || new Set(seats.map(r => r.appId)).size !== seats.length) throw new Error('Refresh apps')
      let total = 0, repeated = 0, reporting = 0, truncated = false
      const summaries = apps.map(a => {
        const row = seats.find(r => r.appId === a.id && r.seat === a.seat && r.nodeId === a.nodeId)
        if (!row) throw new Error('Seat changed')
        if (row.counts) {
          const duplicates = row.repeated ?? 0
          if (!Number.isInteger(duplicates) || duplicates < 0 || duplicates > row.counts.functions.lines) throw new Error('Invalid repeated count')
          reporting++
          total += row.counts.functions.lines
          repeated += duplicates
          truncated ||= !!row.counts.truncated
        }
        return a.seat + ' · ' + a.nodeId + ' · ' + (row.counts ?
          'PostgREST ' + summary(row.counts.rest, a.rest) + ' · Functions ' + summary(row.counts.functions, a.functions) : 'Logs unavailable')
      })
      if (reporting) summaries.push(`Functions across ${reporting} of ${apps.length} seats · ${total - repeated} lines after removing ${repeated} repeated event IDs.` +
        (truncated ? ' Some IDs exceeded the deduplication limit.' : ''))
      setLines(summaries)
    } catch {
      setLines(['Could not confirm log counts. Refresh apps and retry.'])
    } finally {
      setPending(false)
    }
  }
  return <section className="space-y-1 text-[13px] text-muted-foreground [overflow-wrap:anywhere]" aria-label="Application log summary">
    <Button variant="outline" size="sm" disabled={pending || disabled} onClick={() => void read()}>
      {pending ? 'Reading logs…' : 'Check log counts'}
    </Button>
    <p>Last 10 minutes, up to 50 lines per replica. Only recognized error and warning levels are counted.</p>
    <div role="status">{lines.map(line => <p key={line}>{line}</p>)}</div>
  </section>
}
