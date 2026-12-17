import { useState } from 'react'
import { startMargin } from './useDCS'
import { APIError } from '@/api/client'
import { Alert, AlertDescription, AlertTitle } from '@/components/ui/alert'
import {
  AlertDialog, AlertDialogAction, AlertDialogCancel, AlertDialogContent, AlertDialogDescription,
  AlertDialogFooter, AlertDialogHeader, AlertDialogTitle,
} from '@/components/ui/alert-dialog'
import { Button } from '@/components/ui/button'
import type { HADCS, HAPrimary, HASwitch } from './types'
import { matchesStandby, type useStandbys } from './useStandbys'
import { matchesSwitch } from './useSwitches'

const hint = 'text-[13px] leading-5 text-muted-foreground'
const advice: Record<string, string> = {
  HA_SWITCH_CONFLICT: 'Refresh the cluster records and check both replicas.',
  HA_SWITCH_UNSUPPORTED: 'Check the Agent and Patroni versions on all three nodes.',
  HA_SWITCH_PENDING: 'The outcome is uncertain. Refresh status before retrying the recorded target.',
  HA_SWITCH_CHANGED: 'The live roles differ from the recorded roles. Check Patroni and etcd before proceeding.',
}

export function SwitchPanel({ primary, run, standbys, disabled, expiresAt, now, record, uncertain }: {
  primary: HAPrimary; run: HADCS; standbys: ReturnType<typeof useStandbys>; disabled: boolean
  expiresAt: string; now: number; record?: HASwitch; uncertain: boolean
}) {
  const [target, setTarget] = useState<HASwitch['target']>()
  const { list, action } = standbys.switches
  const request = action.variables?.primary.id === primary.id ? action.variables : undefined
  const replicas = standbys.list.data?.filter(s => s.serverId === primary.serverId)
  const ready = primary.state === 'running' && standbys.list.isSuccess && replicas?.length === 2 &&
    replicas.every(s => s.state === 'running' && matchesStandby(s, primary, run))
  const refresh = <Button variant="ghost" size="sm" disabled={action.isPending || list.isFetching || standbys.list.isFetching}
    onClick={async () => {
      const result = await list.refetch()
      if (result.isSuccess) action.reset()
      void standbys.list.refetch()
    }}>Refresh roles</Button>
  if (list.isPending) return <p role="status" className={hint}>Checking database roles…</p>
  if (uncertain || list.isError || (record && !matchesSwitch(record, primary))) return <Alert variant="destructive">
    <AlertTitle>Cannot confirm database roles</AlertTitle>
    <AlertDescription>Refresh the cluster records before managing Patroni.{refresh}</AlertDescription>
  </Alert>
  if (!list.data || (!ready && !record && !request)) return null
  const pending = record?.state === 'switching'
  const remaining = Date.parse(expiresAt) - now
  const locked = disabled || !ready || list.isFetching || standbys.list.isFetching || action.isPending || !(remaining > (record ? 0 : startMargin))
  const node = (seat: string) => run.members.find(m => m.seat === seat)?.nodeId
  const cancel = pending && target === record.leader
  const submit = (seat: HASwitch['target'] | 'verify') => {
    if (seat !== 'verify' && standbys.writers.action.variables?.primary.id === primary.id) standbys.writers.action.reset()
    action.mutate({ primary, record, target: seat, expiresAt })
  }
  const choose = (seat: HASwitch['target'], label: string) =>
    <Button variant="outline" size="sm" disabled={locked} onClick={() => setTarget(seat)}>{label}</Button>
  return <section aria-label="Planned switchover" className="min-w-0 space-y-2">
    <div className="flex flex-wrap items-center justify-between gap-2"><h5 className="font-medium">Planned switchover</h5>{refresh}</div>
    {request && action.isPending ? <p role="status" className={hint}>Confirming database roles…</p> :
      pending ? <p role="status" className={hint}>Switchover pending from seat {record.leader} to seat {record.target}. The current leader is unconfirmed.</p> :
        record && <p className={hint}>Recorded leader · Seat {record.leader} ({node(record.leader)}). Return to A before stopping members.</p>}
    <p className={hint}>Writes may pause. Automatic failover is disabled. This does not publish or redirect an external traffic endpoint.</p>
    {remaining <= startMargin && <p role="alert" className={hint}>
      {!record ? 'Starting a switch requires more than 10 minutes of certificate validity.' :
        remaining > 0 ? 'Return to A before the certificates expire. Shutdown stays locked until then.' :
          'Certificates expired. Role checks and shutdown are blocked. Preserve all volumes.'}
    </p>}
    {!ready && <p className={hint}>Refresh all three running members before changing roles.</p>}
    <div className="flex flex-wrap gap-2">
      {pending ? <>{choose(record.target, 'Retry switch to ' + record.target)}{choose(record.leader, 'Cancel pending switch')}</> :
        record ? <>
          <Button variant="outline" size="sm" disabled={locked} onClick={() => submit('verify')}>Recheck roles</Button>
          {choose('A', 'Return to A')}
        </> : <>{choose('B', 'Switch to B')}{choose('C', 'Switch to C')}</>}
    </div>
    {request && action.isSuccess && action.data?.id === record?.id && request.target === 'verify' &&
      action.data.leader === record?.leader && action.data.updatedAt === record?.updatedAt && !pending && <p role="status" className={hint}>Leader and replicas verified.</p>}
    {request && action.isError && <Alert variant="destructive">
      <AlertTitle>Could not confirm database roles</AlertTitle>
      <AlertDescription>{(action.error instanceof APIError && Object.hasOwn(advice, action.error.code) && advice[action.error.code]) ||
        'Refresh roles and check Patroni on all three nodes.'}</AlertDescription>
    </Alert>}
    <AlertDialog open={!!target} onOpenChange={open => { if (!open) setTarget(undefined) }}>
      <AlertDialogContent>
        <AlertDialogHeader>
          <AlertDialogTitle>{cancel ? 'Cancel pending switch?' : 'Switch leadership to seat ' + target + '?'}</AlertDialogTitle>
          <AlertDialogDescription>
            {cancel ? <>Cancellation requires confirmation that the original leader on {node(record.leader)} still holds write authority.</> :
              <>Make {target && node(target)} the database leader. Writes may pause and clients may need to reconnect.
                External traffic will not be redirected.</>}
          </AlertDialogDescription>
        </AlertDialogHeader>
        <AlertDialogFooter>
          <AlertDialogCancel>Cancel</AlertDialogCancel>
          <AlertDialogAction variant="destructive" disabled={locked || !target} onClick={() => {
            if (target) submit(target)
            setTarget(undefined)
          }}>{cancel ? 'Confirm cancellation' : 'Confirm switch'}</AlertDialogAction>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>
  </section>
}
