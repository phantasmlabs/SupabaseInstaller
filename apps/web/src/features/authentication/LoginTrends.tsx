import { useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { apiFetch } from '@/api/client'
import { Button } from '@/components/ui/button'
import { channels } from './SocialCredentials'

type Day = {
  day_utc: string
  provider: string
  logins: number
  unique_users: number
  recorded_links: number
  recorded_unlinks: number
}

export function LoginTrends({ project, ha = false }: { project: string; ha?: boolean }) {
  const path = `/api/${ha ? 'ha/servers' : 'projects'}/${encodeURIComponent(project)}/auth/login-report`
  const report = useQuery({
    queryKey: [path], queryFn: () => apiFetch<{days: Day[]}>(path),
    retry: false, staleTime: 60_000, refetchInterval: 60_000, gcTime: 0,
  })
  return <section aria-label="Social login activity" className="grid min-w-0 gap-4 rounded-xl border border-border p-4">
    <div className="flex items-center justify-between gap-2">
      <h2 className="font-medium">Social login activity</h2>
      <Button size="sm" variant="outline" disabled={report.isFetching} onClick={() => report.refetch()}>Refresh report</Button>
    </div>
    {report.isPending ? <p role="status">Loading login report…</p> :
      report.isError ? <p className="text-sm text-muted-foreground">Report unavailable. {ha ? 'Check the active writer and node agent versions or import totals below.' : 'Check the project database and Provisioner version or use the audit SQL below.'}</p> :
      <TrendChart rows={report.data.days} />}
  </section>
}

export function TrendChart({ rows }: { rows: Day[] }) {
  const [range, setRange] = useState(7)
  const [channel, setChannel] = useState('')
  const now = Date.now()
  const days = Array.from({ length: range }, (_, i) => new Date(now - (range - i - 1) * 86400000).toISOString().slice(0, 10))
  const selected = rows.filter(row => days.includes(row.day_utc))
  const filtered = selected.filter(row => !channel || row.provider === channel)
  const counts = days.map(day => filtered.filter(row => row.day_utc === day).reduce((n, row) => n + row.logins, 0))
  const peak = Math.max(1, ...counts)
  const total = counts.reduce((n, c) => n + c, 0)
  return <div className="grid min-w-0 gap-4 text-sm">
    <div className="flex flex-wrap items-center justify-between gap-3">
      <div><strong aria-label="Total attributed logins" className="text-2xl tabular-nums">{total.toLocaleString()}</strong> logins
        <span className="ml-3 text-muted-foreground">{filtered.reduce((n,r) => n + r.recorded_links, 0)} links · {filtered.reduce((n,r) => n + r.recorded_unlinks, 0)} unlinks recorded</span>
      </div>
      <div className="flex gap-2">
        <select aria-label="Report provider" className="rounded-md border border-border bg-background p-1" value={channel} onChange={e => setChannel(e.target.value)}>
          <option value="">All channels</option>
          {channels.map(c => <option key={c.id} value={'custom:' + c.id}>{c.name}</option>)}
        </select>
        <select aria-label="Report period" className="rounded-md border border-border bg-background p-1" value={range} onChange={e => setRange(Number(e.target.value))}>
          <option value={7}>7 days</option><option value={30}>30 days</option>
        </select>
      </div>
    </div>
    {filtered.length === 0 ? <p className="py-3 text-muted-foreground">No attributed events in this period.</p> :
      <div>
        <div className="flex h-28 items-end gap-1 border-b border-border bg-muted/30 px-1" role="list" aria-label="Daily logins in UTC">
          {days.map((day,i) => <div key={day} role="listitem" title={day + ' · ' + counts[i] + ' logins'} aria-label={day + ' · ' + counts[i] + ' logins'} className="flex h-full min-w-0 flex-1 flex-col items-center justify-end">
            {range === 7 && <span className="text-xs tabular-nums">{counts[i]}</span>}
            <div className="w-full max-w-16 rounded-t-sm bg-emerald-500" style={{height: counts[i] ? Math.max(2, 78 * counts[i] / peak) + '%' : 0}} />
          </div>)}
        </div>
        <div className="mt-1 flex justify-between text-xs text-muted-foreground"><span>{days[0]}</span><span>UTC</span><span>{days.at(-1)}</span></div>
      </div>}
    <div className="grid grid-cols-2 gap-2 sm:grid-cols-4">{channels.map(c => {
      const name = 'custom:' + c.id
      const count = selected.filter(r => r.provider === name).reduce((n,r) => n + r.logins, 0)
      return <button key={name} type="button" aria-pressed={channel === name} onClick={() => setChannel(channel === name ? '' : name)}
        className="flex justify-between rounded-md border border-border p-2 hover:bg-muted aria-pressed:border-emerald-500">
        {c.name} <strong>{count}</strong>
      </button>
    })}</div>
    <p className="text-xs text-muted-foreground">GoTrue audit events with a recorded provider. Counts exclude unattributed events. Some versions omit links.</p>
    {!!filtered.length && <details><summary className="cursor-pointer">Daily breakdown</summary>
      <div className="max-h-56 overflow-auto"><table className="w-full text-left text-xs">
        <thead><tr>{['UTC date','Provider','Logins','Unique users','Links','Unlinks'].map(h => <th className="p-2" key={h}>{h}</th>)}</tr></thead>
        <tbody>{filtered.map(r => <tr key={r.day_utc + r.provider}>{[r.day_utc, r.provider, r.logins, r.unique_users, r.recorded_links, r.recorded_unlinks].map((v,i) => <td className="p-2" key={i}>{v}</td>)}</tr>)}</tbody>
      </table></div>
    </details>}
  </div>
}

function parseReport(raw: string): Day[] {
  const rows: unknown = JSON.parse(raw)
  if (!Array.isArray(rows) || rows.length > 124) throw Error()
  const seen = new Set<string>()
  for (const row of rows) {
    const key = row.day_utc + row.provider
    if (!channels.some(c => 'custom:' + c.id === row.provider) || seen.has(key) ||
      !/^\d{4}-\d{2}-\d{2}$/.test(row.day_utc) || new Date(row.day_utc).toISOString().slice(0,10) !== row.day_utc ||
      Object.keys(row).length !== 6 || row.unique_users > row.logins ||
      ![row.logins,row.unique_users,row.recorded_links,row.recorded_unlinks].every(v => Number.isSafeInteger(v) && v >= 0)) throw Error()
    seen.add(key)
  }
  return rows
}

export function LocalReport() {
  const [rows,setRows] = useState<Day[]>()
  const [invalid,setInvalid] = useState(false)
  return <div className="mt-4 grid gap-3">
    <label>Paste the JSON array returned by the report query. Data stays in this tab.
      <textarea className="mt-1 w-full rounded-md border border-border bg-background p-2" spellCheck={false}
        aria-label="Audit totals JSON" onChange={event => {
          const raw = event.currentTarget.value
          event.currentTarget.value = ''
          try {
            if (raw.length > 65536) throw Error()
            setRows(parseReport(raw))
            setInvalid(false)
          } catch {
            setRows(undefined)
            setInvalid(true)
          }
        }} />
    </label>
    {invalid && <p role="alert">Paste only the JSON array of daily totals.</p>}
    {rows && <>
      <Button type="button" variant="outline" onClick={() => setRows(undefined)}>Clear imported totals</Button>
      <TrendChart rows={rows} />
    </>}
  </div>
}
