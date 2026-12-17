/// <reference types="vite/client" />
import { LocalReport } from './LoginTrends'
import { CopyButton } from '@/components/app/CopyButton'
import report from './social-audit.sql?raw'

export function LoginReport({ local = false }: { local?: boolean }) {
  const sql = local ? "SELECT coalesce(json_agg(report),'[]'::json) FROM (\n" + report.trim().replace(/;$/, '') + "\n) report;" : report
  return <details className="rounded-lg border border-border p-4 text-sm">
    <summary className="cursor-pointer font-medium">GoTrue login audit · 30 days</summary>
    <div className="my-3 flex items-center justify-between gap-3">
      <p>Run this read-only query in the project database with audit access. It counts explicitly attributed logins and identity changes by UTC day. Some GoTrue versions omit link events.</p>
      <CopyButton label="login audit SQL" value={sql} />
    </div>
    <pre className="max-h-56 overflow-auto rounded-md bg-muted p-3 text-xs">{sql}</pre>
    {local && <LocalReport />}
  </details>
}

export type Activity = { at: string; stage: string; result: string; elapsedMs: number }

export function SocialActivity({ events }: { events?: Activity[] | null }) {
  if (events === undefined) return null
  const callbacks = events?.filter(e => e.stage === '/callback') ?? []
  const passed = callbacks.filter(e => e.result === 'ok').length
  const rate = callbacks.length ? Math.round(100 * passed / callbacks.length) + '%' : '—'
  return <details className="min-w-0 rounded-lg border border-border p-4 text-sm">
    <summary className="cursor-pointer font-medium">Gateway activity · {rate} callback success</summary>
    {events == null ? <p role="alert">Activity unavailable</p> : !events.length ? <p className="mt-3">No recorded events yet.</p> :
      <div className="mt-3 grid gap-3">
        <p>{passed} accepted · {callbacks.length - passed} unsuccessful · {events.filter(e => e.stage === '/userinfo' && e.result === 'ok').length} identity responses</p>
        <p className="text-xs text-muted-foreground">Latest {events.length} gateway events, including link attempts and retries. A callback can succeed before GoTrue issues a session.</p>
        <div className="max-h-72 overflow-auto">
          <table className="w-full text-left text-xs">
            <thead><tr>{['Local time', 'Stage', 'Result', 'Duration'].map(label => <th key={label} className="p-2">{label}</th>)}</tr></thead>
            <tbody>{events.map((e,index) => <tr key={index} className="border-t border-border">
              <td className="p-2">{new Date(e.at).toLocaleString()}</td>
              <td className="p-2">{e.stage.slice(1)}</td>
              <td className="p-2">{e.result.replaceAll('_',' ')}</td>
              <td className="p-2">{e.elapsedMs} ms</td>
            </tr>)}</tbody>
          </table>
        </div>
      </div>}
  </details>
}
