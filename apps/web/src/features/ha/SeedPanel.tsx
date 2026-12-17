import { Database, RefreshCw, ShieldCheck } from 'lucide-react'
import { useState } from 'react'
import { APIError } from '@/api/client'
import { Alert, AlertDescription, AlertTitle } from '@/components/ui/alert'
import {
  AlertDialog, AlertDialogAction, AlertDialogCancel, AlertDialogContent, AlertDialogDescription,
  AlertDialogFooter, AlertDialogHeader, AlertDialogTitle,
} from '@/components/ui/alert-dialog'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Spinner } from '@/components/ui/spinner'
import type { HADCS, HAServer } from './types'
import { startMargin } from './useDCS'
import { matchesSeed, type useSeeds } from './useSeeds'

const advice: Record<string, string> = {
  HA_SEED_UNSUPPORTED: 'Check the PostgreSQL image and Agent version on seat A.',
  HA_SEED_CONFLICT: 'Refresh the server, certificates, workspace and etcd status.',
  HA_SEED_CHANGED: 'The offline volumes could not be verified. Preserve both volumes and check their ownership.',
  HA_SEED_NOT_FOUND: 'Refresh initialization to check the current record.',
}

const hint = 'text-[13px] leading-5 text-muted-foreground'

export function SeedPanel({ run, server, seeds, disabled, expiresAt, now }: {
  run: HADCS; server: HAServer; seeds: ReturnType<typeof useSeeds>; disabled: boolean; expiresAt: string; now: number
}) {
  const [open, setOpen] = useState(false)
  const { action, list } = seeds
  const seed = list.data?.find(s => s.serverId === server.id)
  const initialized = seed?.state === 'initialized'
  const expiring = Date.parse(expiresAt) <= now + startMargin
  const locked = disabled || list.isFetching || (initialized ? Date.parse(expiresAt) <= now : expiring)
  const current = action.variables?.run.id === run.id
  const busy = current && action.isPending
  const checked = current && action.isSuccess && action.data.seed.id === seed?.id && action.data.seed.systemId === seed.systemId
  const node = server.members[0].nodeId

  function submit() {
    setOpen(false)
    action.mutate({ run, previous: seed, expiresAt })
  }

  return <section className="min-w-0 space-y-3 border-t pt-3" aria-label="PostgreSQL initialization">
    <div className="flex flex-wrap items-center justify-between gap-2">
      <div className="flex flex-wrap items-center gap-2">
        <h5 className="font-medium">PostgreSQL 17 · Seat A</h5>
        {seed && list.isSuccess && matchesSeed(seed, run) &&
          <Badge variant="secondary">{initialized ? 'Initialized' : 'Initialization pending'}</Badge>}
      </div>
      <Button variant="ghost" size="sm" disabled={list.isFetching || action.isPending}
        onClick={() => { action.reset(); void list.refetch() }}>
        <RefreshCw className={list.isFetching ? 'animate-spin' : ''} />Refresh initialization
      </Button>
    </div>
    {list.isPending ? <p role="status" className={hint}>Checking PostgreSQL initialization…</p> :
      list.isError || (seed && !matchesSeed(seed, run)) ? <Alert variant="destructive">
        <AlertTitle>Cannot confirm PostgreSQL identity</AlertTitle>
        <AlertDescription>Refresh the server, workspace and initialization records before proceeding.</AlertDescription>
      </Alert> : list.data === null ? <p className={hint}>This Manager does not support PostgreSQL initialization.</p> : <>
        {!initialized && <p className={hint}>Initialize persistent database volumes on <strong>{node}</strong> only.
          PostgreSQL stays offline afterward. Seats B and C are not cloned.</p>}
        {initialized ? <>
          <p className={hint}>System ID <code className="break-all">{seed.systemId}</code></p>
          <Button variant="outline" size="sm" disabled={locked} onClick={submit}>
            {busy ? <Spinner /> : <ShieldCheck />}Recheck offline volumes
          </Button>
        </> : <>
          {!seed && <p className={hint}>Initialization requires PostgreSQL certificates. For older etcd-only installations, stop etcd, replace the certificates and restart etcd first.</p>}
          {seed && <p className={hint}>Retry uses the same initialization record. Preserve both volumes.</p>}
          {expiring && <p className={hint}>Initialization requires more than 10 minutes of certificate validity.</p>}
          <Button variant="outline" size="sm" disabled={locked} onClick={() => setOpen(true)}>
            {busy ? <Spinner /> : <Database />}{busy ? 'Initializing…' : seed ? 'Retry initialization' : 'Initialize PostgreSQL'}
          </Button>
          <AlertDialog open={open} onOpenChange={setOpen}>
            <AlertDialogContent className="max-h-[90dvh] overflow-y-auto [overflow-wrap:anywhere]">
              <AlertDialogHeader>
                <AlertDialogTitle>Initialize PostgreSQL on seat A?</AlertDialogTitle>
                <AlertDialogDescription>
                  Manager will send the database password and JWT secret for <strong>{server.slug}</strong> to the Agent on
                  {' '}<strong>{node}</strong> over mutual TLS. The Agent will write PostgreSQL 17 data to dedicated Docker volumes.
                  It verifies SQL and replication over TLS before shutdown. This blocks workspace cleanup and server retirement.
                  <span className="mt-2 block">PostgreSQL will remain offline after initialization. No standby will be cloned.</span>
                </AlertDialogDescription>
              </AlertDialogHeader>
              <AlertDialogFooter>
                <AlertDialogCancel>Cancel</AlertDialogCancel>
                <AlertDialogAction disabled={locked} variant="destructive" onClick={submit}>Confirm initialization</AlertDialogAction>
              </AlertDialogFooter>
            </AlertDialogContent>
          </AlertDialog>
        </>}
        {checked && !disabled && <p role="status" className={hint}>Offline database volumes confirmed at {new Date(action.data.checked).toLocaleTimeString()}.</p>}
        {current && action.isError && <Alert variant="destructive">
          <AlertTitle>{action.variables.previous?.state === 'initialized' ? 'Offline volume check failed' : 'Initialization could not be confirmed'}</AlertTitle>
          <AlertDescription>{(action.error instanceof APIError && Object.hasOwn(advice, action.error.code) && advice[action.error.code]) ||
            'Preserve existing data. Check the Agent, database image and volumes on seat A, then refresh initialization.'}</AlertDescription>
        </Alert>}
      </>}
  </section>
}
