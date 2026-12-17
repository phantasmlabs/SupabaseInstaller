import { useState } from 'react'
import { apiFetch } from '@/api/client'
import { Button } from '@/components/ui/button'
import { readStatus, matchesServer } from './useServerFiles'
import type { HAServer, HATrust } from './types'

type Plan = { joint?: boolean; currentId: string; nextId: string; goal: number; verified: number; pending: number; seatSha256: string[]; digest: string }
const phases = ['Original roots', 'Dual roots', 'New leaves', 'New roots only']
const hash = (value: unknown) => typeof value === 'string' && /^[0-9a-f]{64}$/.test(value)
type Rotation = { currentId: string; next: HATrust; digests: string[] }
const path = '/api/ha/trust-rotations'

export function RotationPanel({ current, server, disabled, stopped, refresh }: { stopped?: { hold: string; run: string }; refresh: () => void; current: HATrust; server: HAServer; disabled: boolean }) {
  const [busy, setBusy] = useState(false)
  const [candidate, setCandidate] = useState<Rotation | null>()
  const [plan, setPlan] = useState<Plan>()
  const [message, setMessage] = useState('')
  const [remove, setRemove] = useState(false)
  const [joint, setJoint] = useState(false)
  const [review, setReview] = useState<string>()
  const dedicated = joint && !stopped
  const target = dedicated && candidate ? path + '/' + current.id + '/' + candidate.next.id + '/joint/complete' : stopped && candidate && '/api/ha/servers/' + server.id + '/maintenance/' + stopped.hold +
    '/runtime/' + stopped.run + '/trust/' + current.id + '/' + candidate.next.id
  const blocked = busy || disabled
  const ready = candidate?.next.state === 'installed' && candidate.digests.every(Boolean)
  async function handoff() {
    if (!target || !ready || blocked || target !== review) return
    setBusy(true)
    setMessage('')
    setReview(undefined)
    try {
      if (await apiFetch(target, { method: 'POST' }) !== undefined) throw new Error()
      setCandidate(undefined)
      setMessage(dedicated ? 'Joint replacement verified. The new generation is active.' : 'Replacement certificates verified. Keep traffic isolated until the cluster restarts.')
    } catch {
      setMessage('Handoff unconfirmed. Stay in maintenance and refresh certificates before retrying.')
    } finally {
      setBusy(false)
      refresh()
    }
  }
  async function request(action: 'read' | 'prepare' | 'verify' | 'delete') {
    setBusy(true)
    setMessage('')
    setRemove(false)
    setReview(undefined)
    setPlan(undefined)
    const base = path + '/' + current.id
    try {
      if (action === 'delete' && candidate) {
        if (await apiFetch(base + '/' + candidate.next.id, { method: 'DELETE' }) !== undefined) throw new Error()
        setCandidate(null)
        setMessage('Candidate removed. Active certificates are unchanged.')
        return
      }
      let row: Rotation
      if (action === 'read') {
        const rows = (await apiFetch<{ rotations: Rotation[] }>(path)).rotations.filter(r => r.currentId === current.id)
        if (!rows.length) { setCandidate(null); return }
        if (rows.length !== 1) throw new Error()
        row = rows[0]
      } else {
        row = await apiFetch<Rotation>(base + (action === 'verify' ? '/verify' : ''), { method: 'POST' })
      }
      const next = readStatus('trust', row.next)
      if (!('expiresAt' in next) || !matchesServer(next, server) || next.id === current.id || row.currentId !== current.id ||
        Date.parse(next.expiresAt) <= Date.parse(current.expiresAt) || !Array.isArray(row.digests) || row.digests.length !== 3 ||
        row.digests.some(d => typeof d !== 'string' || (d !== '' && !/^[a-f0-9]{64}$/.test(d))) ||
        (action !== 'read' && (next.state !== 'installed' || !row.digests.every(Boolean) ||
          (candidate && (candidate.next.id !== next.id || (ready && candidate.digests.join() !== row.digests.join())))))) throw new Error()
      setCandidate({ currentId: current.id, next, digests: row.digests })
      if (action !== 'read') setMessage('All three seats confirmed dual trust. This check does not change running services.')
    } catch {
      setCandidate(undefined)
      setMessage('Cannot confirm rotation. Check all Agents and refresh the candidate.')
    } finally { setBusy(false) }
  }
  async function reload(goal: number, reviewed?: Plan) {
    if (!candidate || !ready || blocked || candidate.currentId !== current.id ||
      (reviewed && (reviewed !== plan || reviewed.nextId !== candidate.next.id || reviewed.currentId !== current.id))) return
    const base = path + '/' + current.id + '/' + candidate.next.id + (joint ? '/joint/' : '/postgres/') + goal
    setBusy(true)
    setMessage('')
    setPlan(undefined)
    try {
      if (reviewed) {
        if (await apiFetch(base + '/apply/' + reviewed.digest, { method: 'POST' }) !== undefined) throw new Error()
        setMessage((joint ? 'Joint phase confirmed. ' : 'PostgreSQL phase confirmed. ') + phases[goal / 3] + '. Verify client connections before continuing.')
        return
      }
      const p = await apiFetch<Plan>(base + '/preview', { method: 'POST' })
      const direction = Math.sign(goal - p.verified)
      if ((p.joint ?? false) !== joint || p.currentId !== current.id || p.nextId !== candidate.next.id || p.goal !== goal || !hash(p.digest) ||
        !Number.isInteger(p.verified) || p.verified < 0 || p.verified > 9 || Math.abs(goal - p.verified) > 3 ||
        (p.pending !== 0 && p.pending !== direction) || !Array.isArray(p.seatSha256) || p.seatSha256.length !== 3) throw new Error()
      const expected = new Set<number>()
      for (let i = p.verified; i !== goal; i += direction) expected.add(Math.min(i, i + direction) % 3)
      if (p.seatSha256.some((v, i) => expected.has(i) ? !hash(v) : v !== '')) throw new Error()
      setPlan(p)
    } catch {
      setMessage(reviewed ? 'Reload not confirmed. Preview the same phase again before retrying.' :
        'Cannot preview this phase. Check the current step, pending direction and Agent connections.')
    } finally { setBusy(false) }
  }
  return <section className="space-y-2 text-[13px] text-muted-foreground" aria-label="Certificate rotation">
    <div className="flex flex-wrap gap-2">
      <Button variant="outline" size="sm" disabled={blocked} onClick={() => void request('read')}>Check rotation candidate</Button>
      {candidate !== undefined && !remove && (!candidate || candidate.next.state === 'installed') &&
        <Button variant="outline" size="sm" disabled={blocked || Date.parse(current.expiresAt) <= Date.now()}
          onClick={() => void request(ready ? 'verify' : 'prepare')}>{ready ? 'Verify dual trust' : 'Prepare dual trust'}</Button>}
      {candidate && !remove && <Button variant="outline" size="sm" disabled={blocked} onClick={() => { setPlan(undefined); setRemove(true) }}>Discard candidate</Button>}
      {candidate && remove && <>
        <Button variant="destructive" size="sm" disabled={blocked} onClick={() => void request('delete')}>Confirm candidate removal</Button>
        <Button variant="outline" size="sm" disabled={blocked} onClick={() => setRemove(false)}>Cancel</Button>
      </>}
    </div>
    {candidate === null && <p>Preparation installs a second certificate set on three nodes without switching active services.</p>}
    {candidate && <p className="break-all">Candidate {candidate.next.id} · {candidate.next.state} · {candidate.digests.filter(Boolean).length}/3 overlap receipts · expires {new Date(candidate.next.expiresAt).toLocaleString()}</p>}
    {ready && !remove && <div className="space-y-2 border-t pt-2">
      {!stopped && <label className="flex items-center gap-2"><input type="checkbox" disabled={blocked} checked={joint}
        onChange={e => { setJoint(e.target.checked); setPlan(undefined); setReview(undefined); setMessage('') }} />
        Joint rotation on dedicated hosts</label>}
      {target && (review === target ? <div className="space-y-2">
        <p>{dedicated ? 'Retire the original roots after all nine joint steps. Verify all three hosts, replication and ingress first. This cannot be undone.' :
          'Remove the original certificates from all three seats and activate this candidate. This cannot be undone. Services stay stopped in maintenance.'}</p>
        <Button size="sm" variant="destructive" disabled={blocked} onClick={() => void handoff()}>Confirm certificate replacement</Button>
        <Button size="sm" variant="outline" disabled={blocked} onClick={() => setReview(undefined)}>Cancel replacement</Button>
      </div> : <Button size="sm" variant="outline" disabled={blocked} onClick={() => { setPlan(undefined); setReview(target) }}>{dedicated ? 'Finish joint rotation' : 'Replace certificates while stopped'}</Button>)}
      <p>{joint ? 'etcd, PostgreSQL, Patroni and clients. Verify ingress on each host.' : 'PostgreSQL only.'} Preview one adjacent phase and authorize its hashes on the listed Agents.</p>
      <div className="flex flex-wrap gap-2">{phases.map((label, i) =>
        <Button key={label} size="sm" variant="outline" disabled={blocked}
          onClick={() => void reload(i * 3)}>Preview {label}</Button>)}</div>
      {plan && plan.currentId === current.id && plan.nextId === candidate?.next.id && <>
        <p>Confirmed steps {plan.verified}/9 · Goal {phases[plan.goal / 3]}{plan.pending !== 0 && ' · Retry pending step'}</p>
        {plan.seatSha256.map((digest, i) => digest && <p key={i} className="break-all font-mono">{'ABC'[i]} · {digest}</p>)}
        {plan.verified !== plan.goal && <Button size="sm" variant="outline" disabled={blocked}
          onClick={() => void reload(plan.goal, plan)}>{joint ? 'Apply reviewed joint phase' : 'Apply reviewed PostgreSQL phase'}</Button>}
      </>}
    </div>}
    {message && <p role="status">{message}</p>}
  </section>
}
