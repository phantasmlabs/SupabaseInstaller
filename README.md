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

See the [installation, upgrade and recovery guide](docs/operations/ha-delivery.md) for the current release limits.

The default installation mode is `standalone`. The optional `--mode cluster`
preview adds [managed nodes](docs/operations/managed-nodes.md). New nodes
start read-only. An administrator can opt a node into `--runtime` and use
the node CLI to create a standalone Server there. A runtime Agent can also use
[its own backup repository](docs/operations/database-backups.md#远端节点仓库). Existing Servers and
the standard creation wizard stay local. In cluster mode, **Projects → Cluster preflight**
checks [placement, fault domains and connection budgets](docs/operations/ha-preflight.md).
Administrators can reserve ports and budget for 15 minutes, recheck all three Agents and download a credential-free database preview for isolated testing.
**Stage configuration** writes one verified preview file per runtime Agent. **Recheck files** reads all three back. Use **Clean up** before releasing the reservation or rotating node credentials.
For a new cluster plan, **Allocate resources** keeps the Manager port and capacity claims until explicitly released. It saves a stable scope and a credential-free configuration without starting a Server. See [persistent allocations](docs/operations/ha-preflight.md#持久分配).

The cluster preview includes **Nodes**, **Clusters** and **Backups**. Operators can prepare [Storage migration](docs/operations/ha-storage-migration.md) and [PostgreSQL 17 copies](docs/operations/ha-postgres-migration.md), or [restore a local recovery point and Manager snapshot offline](docs/operations/ha-region.md). After allocation, [create or resume a private cluster](docs/operations/ha-preflight.md#创建或续建私有集群). Production release remains gated.

For HA deployments, configure [online PostgreSQL backups](docs/operations/ha-postgres-migration.md#ha-在线基础备份策略) separately from [regional database and object recovery](docs/operations/ha-region-cluster.md). [Cutover orchestration](docs/operations/ha-cutover.md) supports a [dedicated Nginx site](docs/operations/ha-site.md) and [three-node regional rebuild](docs/operations/ha-rebuild.md). For dedicated EC2 and S3 recovery, [install the site, witness and guard roles](docs/operations/ha-delivery.md#地域角色安装). Before rebuilding, opt into [one synchronous failover](docs/operations/ha-region-control.md#恢复后的自动选主) and [continuous WAL archiving](docs/operations/ha-region-archive.md) as needed. After activation, [register the recovered cluster](docs/operations/ha-region-report.md) for signed status reports. The [AWS guard](docs/operations/ha-guard.md) can stop registered source instances and restrict IAM writes. Other environments and ordinary migrations require a site-specific authority.

For an enrolled HA cluster, the node installer can manage [writer-bound background jobs and single-active Realtime](docs/operations/ha-preflight.md#随写主接管的后台任务与-realtime). Both services are opt-in.

On a prepared experimental allocation, **Start or resume HA lab** starts the database, proxies, application replicas and private gateways. The cluster installer supports [optional Auth, Storage and Supavisor](docs/operations/ha-preflight.md#在新实验集群启用-authstorage-和-supavisor) via `--ha-app-services`. For maintenance, move upstream traffic away before using [Stop HA lab](docs/operations/ha-preflight.md#整组停服与恢复). Existing installations can [check their database roles](docs/operations/ha-app-service-upgrade.md) before enabling the extra services.

**Prepare server** reserves the slug and HTTP host and saves an immutable startup manifest with separately encrypted project keys. Review or download the manifest in [HA preflight](docs/operations/ha-preflight.md#准备-server-身份). You can [check all three application configurations or run an isolated PostgREST and Functions lab](docs/operations/ha-preflight.md#本地检查应用配置) using the downloaded allocation and manifest. You can also [run the three etcd members](docs/operations/ha-preflight.md#启停三成员-etcd) on a dedicated experimental allocation. Persistent etcd data prevents retirement even after shutdown. You can [initialize PostgreSQL 17 offline on seat A](docs/operations/ha-preflight.md#离线初始化-postgresql-17). You can then [start, verify and stop Patroni on seat A](docs/operations/ha-preflight.md#运行-a-席-patroni) on an arm64 lab host. You can [clone and manage physical standbys on seats B and C](docs/operations/ha-preflight.md#克隆和管理-bc-备库). With all three members healthy, [switch leadership to B or C and return to A](docs/operations/ha-preflight.md#计划切换和回切). Optional [private Envoy proxies](docs/operations/ha-preflight.md#私网双写入口) follow the writable database and verify SQL over TLS. You can [start private PostgREST replicas and Edge runtimes](docs/operations/ha-preflight.md#托管私网应用副本) per seat. You can [select or roll back trusted single-file and multi-file TypeScript functions](docs/operations/ha-preflight.md#私网函数版本管理) before starting applications. New function deployments [verify project JWTs](docs/operations/ha-preflight.md#函数鉴权与升级). Restart existing application seats to enable verification. [Managed private Envoy gateways](docs/operations/ha-preflight.md#托管私网-http-网关) can run on multiple application seats with shared and per-seat DNS names. Automatic failover and public application ingress remain disabled. On the three enrolled runtime Agents, you can [prepare and verify empty node workspaces](docs/operations/ha-preflight.md#准备节点工作目录) and [install and recheck short-lived etcd and PostgreSQL certificates](docs/operations/ha-preflight.md#下发-etcd-证书). Remove both before retiring the identity and releasing the allocation.
The [isolated bootstrap lab](docs/operations/ha-lab.md#从三台临时-agent-的暂存文件引导) tests fresh database initialization, rollback and replica restart with a temporary Manager and three loopback Agents.
With one arm64 Docker engine, [run the combined failure drill](docs/operations/ha-lab.md#单机模拟整席掉线) to exercise mutual TLS for etcd, loss of a complete database seat during concurrent writes and refusal of writes without a quorum.
The five-step planner shows a draft summary and [per-seat connection budgets and resource headroom](docs/operations/ha-preflight.md#各席位容量明细). Preflight also estimates [reconnect batches](docs/operations/ha-preflight.md#重连预算) for database backends and pooled clients. The optional [retry comparison](docs/operations/ha-lab.md#同一次故障对比重试策略) measures the recovery delay and retry load of two client policies on one engine.

In cluster mode, use [Create or resume private cluster](docs/operations/install.md#create-a-private-cluster)
for a fresh allocation. The installer keeps public cutover and production HA disabled.
The separate [regional recovery procedure](docs/operations/ha-delivery.md#地域角色安装)
defaults to a fixed primary. Before the first rebuild, operators can opt into
[one synchronous failover](docs/operations/ha-rebuild.md#允许恢复后自动选主) with `autoFailover: true`
and [continuous WAL archiving](docs/operations/ha-region-archive.md) with `archive: true`.
See the [local validation report](docs/superpowers/specs/2026-12-13-local-ha-validation.md)
and the separate [independent-host acceptance checklist](docs/operations/ha-host-acceptance.md)
for the release criteria.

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

When the Functions service is enabled, open a server's **Functions** workspace
and upload one ZIP per function. The archive must be named
`function-name.zip` (the page also asks for the function name) and contain a
root-level `index.ts`. Archives are capped at 20 MiB, validated and extracted
by the private Provisioner, and only the current and previous releases are
retained. Each deployment restarts only the Functions container; the Actions
menu provides **View logs**, rollback, and exact-name-confirmed deletion.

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
