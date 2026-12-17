import { RotationPanel } from './RotationPanel'
import { FolderPlus, RefreshCw, ShieldCheck, Trash2 } from 'lucide-react'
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
import type { HAServer } from './types'
import { matchesServer, sameFiles, type FileStatus, type ServerFiles } from './useServerFiles'

const hint = 'text-[13px] leading-5 text-muted-foreground'
const states = { installing: 'Installing', installed: 'Installed', preparing: 'Preparing', ready: 'Ready', removing: 'Cleanup pending' }
const panels = {
  trust: {
    region: 'etcd and PostgreSQL certificates', heading: 'etcd mutual TLS and PostgreSQL TLS', subject: 'Certificate', operation: 'installation',
    create: 'Install certificates', pending: 'Installing…', createTitle: 'Install etcd and PostgreSQL certificates?',
    removeTitle: 'Remove etcd and PostgreSQL certificates?', confirmCreate: 'Confirm installation', confirmRemove: 'Confirm removal',
    summary: 'New installations include short-lived etcd and PostgreSQL certificates for all three nodes. Each node receives only its own private keys. No database starts and no traffic is switched.',
    cleanup: 'Remove the certificates from all three nodes before retiring this server, even after expiry.',
  },
  workspaces: {
    region: 'Node workspaces', heading: 'Node directories and configuration', subject: 'Workspace', operation: 'preparation',
    create: 'Prepare workspaces', pending: 'Preparing…', createTitle: 'Prepare node workspaces?',
    removeTitle: 'Remove node workspaces?', confirmCreate: 'Confirm workspace preparation', confirmRemove: 'Confirm workspace removal',
    summary: 'Each Agent prepares empty pgdata, pgconfig and etcd directories and fixed configuration for etcd, Patroni and, on writer nodes, Envoy. No containers start. Certificates are managed separately.',
    cleanup: 'Remove the workspaces from all three nodes before retiring this server. Cleanup protects initialized and non-empty data directories.',
  },
}
const advice: Record<string, string> = {
  HA_TRUST_UNSUPPORTED: 'Update all three Agents before installing certificates.',
  HA_SERVER_KEYS_UNAVAILABLE: 'Check the Manager master key and server identity before retrying.',
  HA_TRUST_CHANGED: 'Check certificate expiry and connectivity to all three Agents.',
  HA_TRUST_CLEANUP_PENDING: 'Restore Agent connectivity and retry certificate cleanup.',
  HA_TRUST_NOT_FOUND: 'Refresh allocations and check the server identity.',
  HA_TRUST_CONFLICT: 'Refresh allocations and check for an unfinished certificate operation.',
  HA_WORKSPACE_UNSUPPORTED: 'Update all three Agents before preparing workspaces.',
  HA_WORKSPACE_CHANGED: 'Check the node configuration and directory contents. Preserve existing data.',
  HA_WORKSPACE_CLEANUP_PENDING: 'Check Agent connectivity, file ownership and whether the directories contain data. Preserve existing data.',
  HA_WORKSPACE_NOT_FOUND: 'Refresh allocations and check the server identity.',
  HA_WORKSPACE_CONFLICT: 'Refresh allocations and check for an unfinished workspace operation.',
}

function Progress({ server, record, expired, subject }: {
  server: HAServer; record: FileStatus; expired: boolean; subject: string
}) {
  const workspace = !('expiresAt' in record)
  const progress = { pending: 'Pending', verified: workspace ? 'Verified on preparation' : 'Verified on install', removed: 'Removed' }
  return <>
    <div className="flex flex-wrap gap-x-4 gap-y-1">
      {!workspace && <time className={hint} dateTime={record.expiresAt}>
        {expired ? 'Expired' : 'Expires'} on all nodes {new Date(record.expiresAt).toLocaleString()}
      </time>}
      <time className={hint} dateTime={record.updatedAt}>Updated {new Date(record.updatedAt).toLocaleString()}</time>
    </div>
    <ul className="grid min-w-0 gap-3 lg:grid-cols-3" aria-label={subject + ' progress'} aria-live="polite">
      {record.members.map((m, i) => <li className="min-w-0 space-y-1 rounded-md bg-muted/40 p-3" key={m.seat}>
        <p className="font-medium">Seat {m.seat} · {m.nodeId}</p>
        {workspace && <p className={hint}>Planned role · {server.members[i].initialization === 'bootstrap' ? 'Initialize primary' : 'Clone standby'}
          {server.members[i].ports.writer && ' · Envoy writer'}</p>}
        <p className={hint}>{progress[m.state]}</p>
        <p className="text-xs text-muted-foreground">SHA-256 <code className="break-all">{m.sha256}</code></p>
      </li>)}
    </ul>
  </>
}

function Confirmation({ server, record, workspace }: { server: HAServer; record?: FileStatus; workspace: boolean }) {
  if (workspace) return record ? <>{record.state === 'preparing' && 'This interrupts preparation. '}
    Manager will only attempt to remove the empty directories and fixed configuration files created by this operation for <strong>{server.slug}</strong>.
    Initialized or non-empty data directories and existing databases are protected. Certificates stay unchanged.</> :
    <>Each Agent will create separate, empty pgdata, pgconfig and etcd directories for <strong>{server.slug}</strong> and write fixed configuration files.
      Seat A is reserved for primary initialization. Seats B and C will clone the primary at startup.
      No containers start, no data is copied and no certificates change.</>
  return record ? <>{record.state === 'installing' && 'This interrupts installation. '}
    Manager will remove the certificate files and private keys for <strong>{server.slug}</strong> from all three nodes.
    If a node is offline, retry cleanup before retiring the server.</> :
    <>Manager will install short-lived etcd and PostgreSQL certificates for <strong>{server.slug}</strong> on all three nodes.
      Each node receives only its own private keys. No database starts and no traffic is switched.</>
}

export function ServerFilesPanel({ server, record, files, disabled, now, confirmingRun, stopped }: {
  stopped?: { hold: string; run: string }
  server: HAServer; record?: FileStatus; files: ServerFiles; disabled: boolean; now: number; confirmingRun?: boolean
}) {
  const [open, setOpen] = useState(false)
  const { collection, list, action, refresh, ready } = files
  const workspace = collection === 'workspaces'
  const copy = panels[collection]
  const name = copy.subject.toLowerCase()
  const failures = {
    create: copy.subject + ' ' + copy.operation + ' could not be confirmed',
    verify: copy.subject + ' check failed',
    remove: copy.subject + ' removal could not be confirmed',
  }
  const request = action.variables?.server.id === server.id && action.variables.server.manifestSha256 === server.manifestSha256
    ? action.variables : undefined
  const mismatch = record && !matchesServer(record, server)
  const expired = !!record && 'expiresAt' in record && Date.parse(record.expiresAt) <= now
  const retry = record?.state === 'removing' || (request?.kind === 'remove' && request.record.id === record?.id && action.isError)
  const checkable = record?.state === 'ready' || (record?.state === 'installed' && !expired)
  const locked = disabled || !ready || list.data === null || !!mismatch
  const writing = action.isPending && request && request.kind !== 'verify'

  function confirm() {
    setOpen(false)
    action.mutate(record ? { kind: 'remove', server, record } : { kind: 'create', server })
  }

  return <section aria-label={copy.region} className="min-w-0 space-y-3 border-t pt-3">
    <div className="flex flex-wrap items-center justify-between gap-2">
      <div className="flex flex-wrap items-center gap-2">
        <h5 className="font-medium">{copy.heading}</h5>
        {record && list.isSuccess && !mismatch && <>
          <Badge variant={retry ? 'destructive' : 'secondary'}>{states[record.state]}</Badge>
          {expired && <Badge variant="destructive">Expired</Badge>}
        </>}
      </div>
      <Button size="sm" variant="ghost" disabled={list.isFetching || action.isPending} onClick={refresh}>
        <RefreshCw className={list.isFetching ? 'animate-spin' : ''} />Refresh {name}s
      </Button>
    </div>
    {list.isPending ? <p role="status" className={hint}>Checking {name} status…</p> :
      list.isError || mismatch ? <Alert variant="destructive">
        <AlertTitle>{copy.subject}{list.isError ? ' status unavailable' : 's do not match the server manifest'}</AlertTitle>
        <AlertDescription>Refresh {name}s before changing them or retiring this server.</AlertDescription>
      </Alert> : list.data === null ? <p className={hint}>This Manager does not support {name} {copy.operation}.</p> :
        <>
          <p className={hint}>{copy.summary}</p>
          {record && <>
            {'expiresAt' in record && record.state === 'installed' &&
              <RotationPanel key={record.id} current={record} server={server} stopped={stopped} refresh={refresh} disabled={locked || !!action.isPending} />}
            <Progress server={server} record={record} expired={expired} subject={copy.subject} />
            <p className={hint}>{record.state === 'removing' && (workspace
              ? 'Check Agent connectivity, file ownership and directory contents before retrying. '
              : 'Reconnect unavailable nodes and retry cleanup. ')}{copy.cleanup}</p>
          </>}
          <div className="flex flex-wrap gap-2">
            {checkable && <Button variant="outline" size="sm" disabled={locked}
              onClick={() => action.mutate({ kind: 'verify', server, record })}>
              {action.isPending && request?.kind === 'verify' ? <Spinner /> : <ShieldCheck />}Recheck {name}s
            </Button>}
            <Button variant={record ? 'destructive' : 'outline'} size="sm" disabled={locked || confirmingRun} onClick={() => setOpen(true)}>
              {writing ? <Spinner /> : record ? <Trash2 /> : workspace ? <FolderPlus /> : <ShieldCheck />}
              {writing ? request.kind === 'create' ? copy.pending : 'Removing…'
                : !record ? copy.create : retry ? 'Retry ' + name + ' cleanup' : 'Remove ' + name + 's'}
            </Button>
          </div>
          {ready && action.isSuccess && request?.kind === 'verify' && checkable && action.data &&
            sameFiles(record, request.record) && <p className={hint} role="status">
              {copy.subject}s matched on all three nodes at {new Date(action.data).toLocaleTimeString()}.
            </p>}
          {ready && action.isSuccess && request?.kind === 'remove' && !record &&
            <p role="status" className={hint}>{copy.subject}s removed from all three nodes.</p>}
          {request && action.isError && <Alert variant="destructive">
            <AlertTitle>{failures[request.kind]}</AlertTitle>
            <AlertDescription>{(action.error instanceof APIError && Object.hasOwn(advice, action.error.code) && advice[action.error.code]) ||
              'Check the current node status and Agent connectivity before retrying.'}</AlertDescription>
          </Alert>}
          <AlertDialog open={open} onOpenChange={setOpen}>
            <AlertDialogContent className="max-h-[90dvh] overflow-y-auto [overflow-wrap:anywhere]">
              <AlertDialogHeader>
                <AlertDialogTitle>{record ? copy.removeTitle : copy.createTitle}</AlertDialogTitle>
                <AlertDialogDescription>
                  <Confirmation server={server} record={record} workspace={workspace} />
                  <span className="mt-2 block">{server.members.map(m => m.nodeId).join(' · ')}</span>
                </AlertDialogDescription>
              </AlertDialogHeader>
              <AlertDialogFooter>
                <AlertDialogCancel>Cancel</AlertDialogCancel>
                <AlertDialogAction variant={record ? 'destructive' : 'default'} disabled={locked || confirmingRun} onClick={confirm}>
                  {record ? copy.confirmRemove : copy.confirmCreate}
                </AlertDialogAction>
              </AlertDialogFooter>
            </AlertDialogContent>
          </AlertDialog>
        </>}
  </section>
}
