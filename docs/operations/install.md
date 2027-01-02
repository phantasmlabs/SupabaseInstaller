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

For new clusters follow the [V3 workflow](k3s-v3.md). Only an existing native catalog enables
[three-seat compatibility](native-ha-compat.md). Check pending reservations and staged files under
**Cluster preflight** before releasing resources. Keep the original Manager database and master key.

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
