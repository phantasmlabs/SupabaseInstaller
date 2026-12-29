# Install Supabase Manager on Ubuntu

Supabase Manager runs Manager and Provisioner as containers and uses a native
host Agent for per-server Nginx sites. Run the installer from the repository
root. It is the only supported production deployment command.

## Prerequisites

- Ubuntu with systemd and outbound access to Ubuntu packages and container images
- For standalone installations, at least 8 GB RAM available to Docker (12 GB recommended for concurrent Supabase runtimes)
- A Cloudflare Origin Certificate and private key already installed on the host
- Cloudflare DNS records that point the Manager and server hostnames to this server

The installer installs Docker Engine/Compose v2, Nginx, and OpenSSL only when
they are absent. It does not create Cloudflare DNS records or certificates.

## Install or upgrade

```sh
sudo ./scripts/install-supabase-manager.sh \
  --public-origin https://manager.example.com \
  --certificate-file /etc/nginx/ssl/cloudflare-origin.pem \
  --certificate-key-file /etc/nginx/ssl/cloudflare-origin.key
```

On first interactive installation, select **1 Standalone** or **2 Cluster**. Both support single-server projects. Cluster adds a server pool and configured K3s projects. Scaling appears when a controller or dashboard is configured. The installer does not provision extra nodes or enable cloud purchases. Non-interactive installation defaults to `--mode standalone`. Upgrades preserve the
saved mode. Changing the saved mode requires `--force`. The experimental
`--mode cluster` enables node management. For V3, follow the [K3s guide](k3s-v3.md).
Measured minimum resources for cluster mode are still pending. Follow the
[managed node guide](managed-nodes.md) to configure a trusted HTTPS endpoint
and pair a node. Nodes start read-only. With `--runtime` on a dedicated node,
administrators can create standalone Servers on that host using the node CLI.
The normal creation wizard continues to use the local host. Plan for the
remote Servers before disabling node management. Switching modes does not
move their data or enable failover.

### Native HA compatibility

The following steps apply to [native three-seat deployments](native-ha-compat.md). Existing native records retain their controls. On a fresh cluster Manager, enable this workflow explicitly with `SBI_NATIVE_HA=1`. K3s deployments use the [V3 workflow](k3s-v3.md).

Open **Projects → New project → Native HA (Patroni)** to
[review a three-node plan](ha-preflight.md). This read-only preview checks
registered Agents, capacity, ports, recovery evidence and failure domains.
After a successful check, **Reserve for 15 min** temporarily holds ports and
capacity in Manager. Open **View reservations** to verify all three Agents,
download an isolated database preview or release the plan. A reservation
does not bind host sockets, start containers or promote a database.
After **Verify again**, **Stage configuration** optionally writes one
credential-free file per runtime Agent. **Recheck files** verifies all three
files and the current reservation again. Manager retries incomplete cleanup. Use **Clean up** before
releasing the reservation, rotating node credentials or disabling cluster mode.
An expired reservation can still have files on an unreachable Agent.
For new plans only, **Allocate resources** converts a verified stage to a
[persistent allocation](ha-preflight.md#持久分配). The Manager claims survive
restart and have no time limit. After automatic file cleanup, use **Recheck
allocation** to check the original placement or **Release allocation** to
return the capacity and ports. A failed cleanup keeps the claims in place.
Optionally [prepare a Server identity](ha-preflight.md#准备-server-身份).
This reserves the slug and HTTP host, stores encrypted project keys in Manager
and records the first startup manifest. It does not start a cluster or send keys
to Agents. Keep the Manager master key separate from database backups. Retire
the identity before releasing the allocation. Retirement invalidates the keys.
Finish cleanup before rotating credentials or disabling node management.
### Create a private cluster

For a fresh allocation, choose at least two writer proxy seats and two gateway
seats. Each application seat needs PostgREST and Functions. For additional
services, pass `--ha-app-services auth,storage,supavisor` or a comma-separated
subset to the Manager installer in cluster mode. Storage also needs
`--ha-storage-s3-endpoint`, `--ha-storage-s3-bucket` and `--ha-storage-s3-region`.
Configure S3 credentials on the Agents only.

After cleaning up staged files, open **Clusters → Manage allocation**.
Choose [Create or resume private cluster](ha-preflight.md#创建或续建私有集群)
and confirm with `CREATE <slug>`. This starts services on the allocated nodes.
Resume the same allocation if interrupted. A `private-ready` receipt records
private routing checks. Public DNS and traffic stay unchanged.

Configure the [online backup policy and backup host timer](ha-delivery.md#管理-ha-在线备份策略)
separately. For an existing Server follow the [migration runbook](ha-cutover.md).
For regional recovery, [install the independent roles](ha-delivery.md#地域角色安装),
[check their configuration](ha-region-check.md) and follow the
[rebuild procedure](ha-rebuild.md) before [registering the recovered cluster](ha-region-report.md).
See [local lab results](../superpowers/specs/2026-12-13-local-ha-validation.md)
and [independent-host acceptance](ha-host-acceptance.md) before planning any cutover.

### Shared backup operations

Both modes support [manual backups for local PostgreSQL 17 Servers](database-backups.md).
For remote standalone Servers in cluster mode, configure a [repository on each runtime Agent](database-backups.md#远端节点仓库).
To opt in on the Manager host, supply both `--backup-root` and `--backup-key-file`, then run
`prepare-backup` for each selected database container as described in the guide.
Upgrades retain these paths. Include `-f deploy/docker-compose.backups.yml` after
the base Compose file when managing a backup-enabled deployment manually.
After a successful manual drill, you can configure
[scheduled database backups](backup-schedule.md) for selected standalone project IDs.
Use [offline export and isolated recovery](isolated-recovery.md) to test a
copy without the original Manager or project. Restored databases start with
networking disabled and remain stopped after the first verification.
After a verified database-only backup, an administrator can separately enable
[completed WAL collection and offline recovery drills](wal-recovery.md) for that base.
By default, collection does not reserve WAL on the source. A local administrator
may explicitly request [bounded source retention](wal-recovery.md#按需保留源库日志).
Release the slot before removing the repository or downgrading the Provisioner.

To include local file-based Storage, Edge Function releases and runtime configuration,
use [local recovery points](local-recovery-points.md) during a maintenance window.
Pause object writes before submitting the job. The same backup paths and key apply.
An optional Storage metadata lock is available for up to five minutes during
capture. Leave it unchecked for the original manual workflow. Verify signing
material offline with [the identity check](local-recovery-points.md#核对-jwt-身份).
New file-based projects use the upstream `stub` directory prefix. Reconfiguration
preserves a known prefix for populated directories and never moves existing objects.
Remote backups, S3/R2 objects, live cutover and full Server recovery remain outside this preview.

For non-default server storage on a fresh install, add `--project-root /srv/supabase/projects`.
Keep the existing root during upgrades. `--force` does not move project files.
The script creates `deploy/.env` mode `0600`, preserves valid existing secrets,
sets managed Nginx mode, installs and explicitly restarts the Agent, then runs
the control-plane Compose stack with `--build --wait`.

Interactive execution may be used when flags are omitted:

```sh
sudo ./scripts/install-supabase-manager.sh
```

Rerun the same command after pulling a new release. It updates Manager,
Provisioner, and the Nginx Agent without deleting Manager volumes, generated
server data, or unrelated Nginx sites.

Open the configured `PUBLIC_ORIGIN`. The first visit creates the administrator
and displays one-time recovery codes.

For public server hosts, configure the Manager hostname separately from each
server's `General.Domain`. The installed native Agent creates and removes only
safe per-server `sites-available`/`sites-enabled` files; `PUBLIC_ORIGIN` alone
does not publish server runtimes. See [Server Supabase host behind Nginx and
Cloudflare](project-host-nginx.md).

To run the disposable HTTP acceptance against an isolated Compose environment,
provide administrator credentials through the environment and run
`SUPABASE_MANAGER_E2E_USERNAME=... SUPABASE_MANAGER_E2E_PASSWORD=... scripts/run-acceptance.sh`.
The script creates Custom + SMTP + Functions, checks OAuth/Functions update
isolation, and cleans up only its own Compose environment.

## Operations

```sh
docker compose -f deploy/docker-compose.yml --env-file deploy/.env ps
docker compose -f deploy/docker-compose.yml --env-file deploy/.env logs --tail=200 manager provisioner
docker compose -f deploy/docker-compose.yml --env-file deploy/.env down
```

The last command stops the control plane without deleting Manager data or any Supabase server data. Do not add `-v` unless deleting the Manager database is intentional.
