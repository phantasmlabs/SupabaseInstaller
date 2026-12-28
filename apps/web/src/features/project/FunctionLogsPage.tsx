import { memo, useEffect, useId, useRef, useState } from 'react'
import { useQuery } from '@tanstack/react-query'
import { ArrowLeft, Pause, Play, RefreshCw, Search } from 'lucide-react'
import { Link, useParams } from 'react-router-dom'
import { displayBlocked, apiFetch } from '@/api/client'
import type { FunctionLogHealth, FunctionLogLevel, FunctionLogPage, FunctionLogRecord } from '@/api/types'
import { PageHeader } from '@/components/app/PageHeader'
import { Alert } from '@/components/ui/alert'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardContent } from '@/components/ui/card'
import { Input } from '@/components/ui/input'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { fetchLogCycle, limitUTF8, makeLogURL, maxRetainedLogs, mergeLogs } from './functionLogWindow'

type LevelFilter = '' | FunctionLogLevel

export function FunctionLogsPage() {
  const { projectId = '', functionName = '' } = useParams()
  const [level, setLevel] = useState<LevelFilter>('')
  const [search, setSearch] = useState('')
  const [debouncedSearch, setDebouncedSearch] = useState('')
  const [paused, setPaused] = useState(false)

  useEffect(() => {
    const timer = window.setTimeout(() => setDebouncedSearch(search), 300)
    return () => window.clearTimeout(timer)
  }, [search])

  const projectPath = encodeURIComponent(projectId)
  return <main className="page function-logs-page" data-density="dashboard">
    <Link className="function-logs-back" to={`/projects/${projectPath}/functions`}><ArrowLeft /> Back to functions</Link>
    <PageHeader eyebrow="Edge Functions / Logs" title={`${functionName} logs`} description="Inspect retained runtime events for this function." actions={<>
      <Button variant="outline" onClick={() => setPaused((value) => !value)}>{paused ? <Play /> : <Pause />}{paused ? 'Resume' : 'Pause'} auto refresh</Button>
    </>} />
    <div className="function-logs-toolbar">
      <label><span>Level</span><Select value={level || 'all'} onValueChange={(value) => setLevel(value === 'all' ? '' : value as LevelFilter)}><SelectTrigger aria-label="Log level"><SelectValue /></SelectTrigger><SelectContent><SelectItem value="all">All levels</SelectItem><SelectItem value="debug">Debug</SelectItem><SelectItem value="info">Info</SelectItem><SelectItem value="warn">Warn</SelectItem><SelectItem value="error">Error</SelectItem></SelectContent></Select></label>
      <label className="function-logs-search"><span className="sr-only">Search logs</span><Search /><Input type="search" aria-label="Search logs" placeholder="Search messages" value={search} onChange={(event) => setSearch(limitUTF8(event.target.value, 256))} /></label>
    </div>
    <LogResults key={JSON.stringify([projectId, functionName, level, debouncedSearch])} projectId={projectId} functionName={functionName} level={level} search={debouncedSearch} paused={paused} />
  </main>
}

type LogWindow = { projectId: string; functionName: string; level: LevelFilter; search: string; paused: boolean }

function LogResults(props: LogWindow) {
  const [blocked, block] = useState(false)
  // Unmount the entire window on denial, including both cursors and the
  // uncached query. A later focus must not repopulate a revoked window.
  if (blocked) return <Alert variant="destructive">Log access could not be verified. Reopen the logs after checking permissions.</Alert>
  return <LogWindowResults {...props} block={block} />
}

function LogWindowResults({ projectId, functionName, level, search, paused, block }: LogWindow & { block: (denied: boolean) => void }) {
  const [records, setRecords] = useState<FunctionLogRecord[]>([])
  const [health, setHealth] = useState<FunctionLogHealth | null>(null)
  const [olderCursor, setOlderCursor] = useState('')
  const [olderPending, setOlderPending] = useState(false)
  const [olderError, setOlderError] = useState('')
  const newerCursor = useRef('')
  const logWindowId = useId()
  const olderRequest = useRef<AbortController | null>(null)
  const base = `/api/projects/${encodeURIComponent(projectId)}/functions/${encodeURIComponent(functionName)}/logs`
  const query = useQuery({
    // The cursor and its retained records belong to this mounted log window.
    queryKey: ['function-logs', projectId, functionName, level, search, logWindowId],
    gcTime: 0,
    queryFn: ({ signal }) => fetchLogCycle(base, level, search, newerCursor.current, signal),
    enabled: Boolean(projectId && functionName),
    retry: false,
    refetchOnWindowFocus: !paused,
    refetchOnReconnect: !paused,
    refetchInterval: current => paused || displayBlocked(current.state.error) ? false :
      !current.state.error && current.state.data?.hasMoreNewer ? 10 : 5_000,
  })

  useEffect(() => () => olderRequest.current?.abort(), [])
  useEffect(() => {
    if (displayBlocked(query.error)) block(true)
  }, [query.error, block])

  useEffect(() => {
    const page = query.data
    if (!page) return
    setRecords((current) => mergeLogs(current, page.logs))
    setHealth(page.health)
    if (page.newerCursor) newerCursor.current = page.newerCursor
    if (page.olderCursor) setOlderCursor((current) => current || page.olderCursor)
  }, [query.data, query.dataUpdatedAt])

  async function loadOlder() {
    if (!olderCursor || olderRequest.current) return
    setOlderPending(true)
    setOlderError('')
    const controller = new AbortController()
    olderRequest.current = controller
    try {
      const page = await apiFetch<FunctionLogPage>(makeLogURL(base, { limit: '200', level, search, before: olderCursor }), { signal: controller.signal })
      if (controller.signal.aborted) return
      setRecords((current) => mergeLogs(current, page.logs))
      setOlderCursor(page.olderCursor)
    } catch (error) {
      if (controller.signal.aborted) return
      if (displayBlocked(error)) return block(true)
      setOlderError(error instanceof Error ? error.message : 'Could not load older logs')
    } finally {
      if (!controller.signal.aborted) setOlderPending(false)
      olderRequest.current = null
    }
  }

  if (query.isPending && records.length === 0) return <Card><CardContent className="function-logs-status">Loading function logs…</CardContent></Card>
  if (displayBlocked(query.error)) return null
  if (query.isError && records.length === 0) return <Alert variant="destructive"><span>Could not load function logs. {query.error.message}</span><Button variant="outline" size="sm" onClick={() => void query.refetch()}>Retry</Button></Alert>

  return <>
    {health && <HealthNotice health={health} />}
    {query.isError && records.length > 0 && <Alert variant="destructive">Could not refresh logs. Previously loaded records are still shown.</Alert>}
    {olderError && <Alert variant="destructive">{olderError}</Alert>}
    <div className="function-logs-actions"><span>{records.length >= maxRetainedLogs ? `Showing latest ${maxRetainedLogs.toLocaleString()} events` : `${records.length} retained ${records.length === 1 ? 'event' : 'events'}`}</span><Button variant="outline" size="sm" disabled={query.isFetching} onClick={() => void query.refetch()}><RefreshCw className={query.isFetching ? 'animate-spin' : ''} /> Refresh</Button></div>
    <LogTable records={records} />
    {olderCursor && records.length < maxRetainedLogs && <div className="function-logs-older"><Button variant="outline" disabled={olderPending} onClick={() => void loadOlder()}>{olderPending ? 'Loading…' : 'Load older'}</Button></div>}
  </>
}

function HealthNotice({ health }: { health: FunctionLogHealth }) {
  const messages: Record<FunctionLogHealth['status'], string> = {
    healthy: 'Log collection healthy',
    dropped: `${health.dropped} log events were dropped; retained records may be incomplete.`,
    offline: 'Log collector is offline or stale.',
    incompatible: 'The runtime logging adapter is incompatible.',
    disabled: 'Functions are disabled. Retained records remain available.',
    not_installed: 'Log collection is not installed. Reconcile this project to install it.',
    storage_error: 'Log storage is unavailable. Previously retained records may still be shown.',
  }
  const warning = health.status !== 'healthy'
  return <Alert variant={warning ? 'destructive' : 'default'}><span>{messages[health.status]}{health.rejected > 0 ? ` ${health.rejected} events were rejected.` : ''}{health.detail ? ` ${health.detail}` : ''}</span></Alert>
}

const LogTable = memo(function LogTable({ records }: { records: FunctionLogRecord[] }) {
  return <Card className="function-logs-card">
    <CardContent className="function-logs-table-wrap">
      {records.length === 0
        ? <div className="function-logs-empty"><p>No retained logs.</p><span>Runtime events will appear here as they are collected.</span></div>
        : <Table>
          <TableHeader><TableRow><TableHead>Timestamp</TableHead><TableHead>Level</TableHead><TableHead>Event type</TableHead><TableHead>Message</TableHead></TableRow></TableHeader>
          <TableBody>{records.map((record) => <LogRow key={record.id} record={record} />)}</TableBody>
        </Table>}
    </CardContent>
  </Card>
})

const LogRow = memo(function LogRow({ record }: { record: FunctionLogRecord }) {
  return <TableRow>
    <TableCell className="function-log-timestamp">{formatTimestamp(record.timestamp)}</TableCell>
    <TableCell><Badge variant={record.level === 'error' ? 'destructive' : 'outline'}>{record.level}</Badge></TableCell>
    <TableCell>{record.eventType}</TableCell>
    <TableCell><pre className="function-log-message">{record.message}{record.truncated ? ' …' : ''}</pre></TableCell>
  </TableRow>
})

function formatTimestamp(value: string) {
  const date = new Date(value)
  return Number.isNaN(date.valueOf()) ? value : date.toLocaleString()
}
