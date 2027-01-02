# Supabase Manager Installer

[Supabase V3 最终方案与真机验收基线](docs/supabase-v3.md) · [K3s V3 操作手册](docs/operations/k3s-v3.md) · [单机演进至标准三节点 Elastic HA](docs/operations/deployment-simplification.md)

[阿里云 Installer 控制台、新建与接入 ECS、日常巡检（待真机验证）](docs/operations/aliyun-automatic.md)

Supabase Manager is a two-container control plane for isolated, pinned
Self-hosted Supabase servers. Manager is the only public HTTP endpoint;
Provisioner is private and is the only process with Docker Socket access.

## Ubuntu installation

For an Ubuntu server with managed Nginx hosts for servers, use the single supported
deployment command. It installs missing host prerequisites, creates and
preserves deployment secrets, starts Manager and Provisioner, and installs then
restarts the native Nginx Agent.

```sh
sudo ./scripts/install-supabase-manager.sh \
  --public-origin https://manager.example.com \
  --certificate-file /etc/nginx/ssl/cloudflare-origin.pem \
  --certificate-key-file /etc/nginx/ssl/cloudflare-origin.key
```

Cloudflare DNS records and a valid Cloudflare Origin Certificate are operator
prerequisites. The installer does not issue certificates or create DNS records.
Rerun the same command after pulling an upgrade; it keeps valid secrets and
server data while rebuilding the control plane and explicitly restarting the
Nginx Agent.

See the [installation guide](docs/operations/install.md) and [V3 deployment options](docs/supabase-v3.md).

The default installation mode is `standalone`. The optional `--mode cluster`
preview adds [managed nodes](docs/operations/managed-nodes.md). New nodes
start read-only. An administrator can opt a node into `--runtime` and use
the node CLI to create a standalone Server there. A runtime Agent can also use
[its own backup repository](docs/operations/database-backups.md#远端节点仓库). Existing Servers and
the standard creation wizard stay local.

For K3s, follow the [V3 installation and evolution guide](docs/operations/k3s-v3.md).
The [two-data-node starter](docs/operations/manager-starter-ha.md) uses the same K3s management path.
Existing [native three-seat HA projects](docs/operations/native-ha-compat.md) retain their management tools automatically.

For local PostgreSQL 17 Servers, [optional encrypted database backups](docs/operations/database-backups.md)
add manual jobs, [opt-in scheduling and alerts](docs/operations/backup-schedule.md),
verification history and a disposable recovery drill. Operators
can also [archive completed WAL segments and test recovery to a time or LSN](docs/operations/wal-recovery.md).
Use [sync-backup and drill history](docs/operations/isolated-recovery.md#增量同步到已挂载的仓库) to update an independent copy on mounted storage and record recovery outcomes.
Source retention via a physical replication slot requires a separate opt-in and
a finite PostgreSQL slot limit.

During a maintenance window, pause object writes and select **Create local recovery point**
to [include local Storage files, Edge Function releases and runtime configuration](docs/operations/local-recovery-points.md).
For extra protection, opt into a temporary Storage metadata write lock. This
still requires pausing uploads and direct file writes. The offline drill can
[check the saved API signing keys against the restored database](docs/operations/local-recovery-points.md#核对-jwt-身份).
Operators can [export a verified encrypted copy and restore a local point to an isolated, restartable database](docs/operations/isolated-recovery.md).
Each point covers one snapshot. WAL replay applies only to database backups.
Remote backups, full Server recovery and guaranteed recovery windows remain under development.

## Docker Desktop development

Use Docker Engine 27+ and Docker Compose v2. Allocate at least 8 GB to Docker
Desktop for a Lightweight server (12 GB is recommended for concurrent work).
On Docker Desktop, `PROJECT_ROOT` must be an absolute shared host path.

### Supabase service memory

The default `SUPABASE_RUNTIME_PROFILE=compact` in `deploy/.env` tunes the
official Envoy, PostgREST, Realtime, Supavisor, Logflare, Storage, Studio and
Postgres Meta processes for a shared host. It reduces worker counts and GC
allocation sizes while preserving the selected services and database connection
limits. CPU-intensive traffic can benefit from more workers. To use the
template defaults, set `SUPABASE_RUNTIME_PROFILE=upstream` and recreate the
Provisioner. New servers use the selected profile. To apply it across an
existing server, schedule a runtime sync. This can also update the official
template and restart services. See the [container measurements and trade-offs](docs/audits/docker-build-runtime.md).

## Start manually

```sh
mkdir -p /Users/Shared/supabase-manager/projects
umask 077
MASTER_ENCRYPTION_KEY="$(openssl rand -base64 32)"
PROVISIONER_TOKEN="$(openssl rand -hex 32)"
install -m 600 /dev/null deploy/.env
sed -e "s#^MASTER_ENCRYPTION_KEY=.*#MASTER_ENCRYPTION_KEY=$MASTER_ENCRYPTION_KEY#" -e "s#^PROVISIONER_TOKEN=.*#PROVISIONER_TOKEN=$PROVISIONER_TOKEN#" deploy/.env.example > deploy/.env.tmp
chmod 600 deploy/.env.tmp
mv deploy/.env.tmp deploy/.env
unset MASTER_ENCRYPTION_KEY PROVISIONER_TOKEN
docker compose -f deploy/docker-compose.yml --env-file deploy/.env up -d --build --wait
```

Open `PUBLIC_ORIGIN`. On the first visit, choose an administrator username and
password in the setup page; the password must contain at least 12 characters.
Save the recovery codes shown by setup because they are displayed only once.
`MASTER_ENCRYPTION_KEY` and `PROVISIONER_TOKEN` are required; the master key
must decode to exactly 32 bytes and the token must contain at least 32 bytes.
The checked-in placeholders are rejected at startup.

For a focused Functions logging check, run `make verify-function-log-pipeline`
with Go, Python 3, Docker, and `supabase/edge-runtime:v1.74.0` available. It runs
an isolated function and collector, verifies real console events in SQLite,
and checks recovery from a persisted incompatibility after a runtime update.
An existing incompatibility is cleared when the first valid function event is
stored; opening the log viewer alone does not invoke a function. After updating
the runtime, invoke an existing read-only health endpoint to verify recovery.

For a disposable end-to-end run, execute `scripts/run-acceptance.sh`. It
creates a fresh control-plane volume and temporary administrator automatically
(or uses `SUPABASE_MANAGER_E2E_USERNAME` and
`SUPABASE_MANAGER_E2E_PASSWORD` when explicitly provided), starts an isolated
Compose environment on port 18081, creates a complete Custom server with SMTP
and Functions, exercises OAuth and Functions updates, and removes only that
disposable server on exit. It never prints generated secrets.

## Security boundary

The browser receives redacted configuration and opaque session cookies. Secret
plaintext is decrypted only for a typed private Provisioner request and is not
stored in SQLite, operation events, logs or browser storage. Physical backups
include sensitive database records and the database configuration key. Keep
the encrypted repository and its dedicated decryption key separate. Raw
`.env` and Compose editing are intentionally unavailable.

## Server operations

Configure [Supabase Auth CAPTCHA](docs/operations/auth-captcha.md) per project under **Authentication → CAPTCHA**. Turnstile and hCaptcha are opt-in. Update clients to send response tokens before enabling protection.

Create a server from the Custom wizard or Lightweight preset, then use the
Server Configuration workspace for safe changes. Every change is an audited
operation with revision checks, health verification, and rollback where
possible. See [server configuration](docs/operations/project-configuration.md)
for section semantics, restart impact, and recovery behavior.

## Edge Functions deployments

With Functions enabled, open a server's **Functions** workspace and upload
one ZIP per function. The archive must be named `function-name.zip` and
contain `index.ts` at the root or in the matching function directory.
Use the Actions menu to view logs, roll back or delete a function.
Managed K3s projects use their separate approval workflow for releases.

Managed function logs are collected independently of the optional
Logflare/Vector Logs service. **View logs** shows recent records for that exact
managed function, refreshes every 5 seconds, and can be paused. The server
retains up to 7 days or 512 MiB across managed function logs; the browser keeps
the latest 2,000 records in its current window. Attribution is exact only for
functions deployed and managed here. After a function is deleted, its retained
records are no longer accessible in the UI. Deleting the server's data removes
its function-log database as well.

## Inspect and stop

```sh
docker compose -f deploy/docker-compose.yml --env-file deploy/.env ps
docker compose -f deploy/docker-compose.yml --env-file deploy/.env logs --tail=200 manager provisioner
docker compose -f deploy/docker-compose.yml --env-file deploy/.env down
```

`down` does not delete Manager data or server data. Delete runtime/data from
the UI after confirming the exact server name; do not use `down -v` unless
removing the control-plane database is intentional.

## Reverse proxy

Publish only Manager through the reverse proxy. Set `PUBLIC_ORIGIN` to the
external HTTPS origin and `SECURE_COOKIES=true`; preserve Host and X-Forwarded-
Proto, and do not proxy the private Provisioner network.

For managed per-server Nginx hosts on Ubuntu, use the one-command installer
above rather than a separate Compose override or Agent command.
