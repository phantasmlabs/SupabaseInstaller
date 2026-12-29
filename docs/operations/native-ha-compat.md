# Native three-seat HA compatibility

This guide covers the original Agent, Patroni and etcd deployment. For K3s single, ha, elastic or the A/B/W starter, use the [V3 guide](k3s-v3.md).

## Availability

- A fresh Manager in cluster mode offers shared node management, standalone backups and configured K3s capabilities. Native cluster planning and its reservation worker are off by default.
- Manager reads the native REST and Functions RPS targets only after selecting native compatibility. Stray `HA_AUTOSCALE_REST_RPS` or `HA_AUTOSCALE_FUNCTIONS_RPS` values alone cannot enable it or block startup. An active native installation still rejects invalid targets.
- At startup, Manager retains native management if the database contains reservations, stages, allocations, native servers or recovery registrations. This includes historical records. Existing native settings also enable compatibility when HA_AUTO_PREPARE_TRUST=1, HA_APP_SERVICES contains a service list, HA_SOCIAL_SERVER_ID is set or HA_AUTOSCALE_SERVER is set.
- To set up a new native deployment explicitly, use cluster mode and set `SBI_NATIVE_HA=1` in `deploy/.env` for Compose, or in the Manager service environment. Recreate the Manager container or restart the service after changing its environment. The default value 0 leaves automatic detection enabled. No database edits are required. Standalone mode does not expose these routes.
- Use `bash scripts/install-supabase-manager.sh --help-native-ha` and `bash scripts/install-supabase-node.sh --help-native-ha` for existing flags and handoff commands. Recovery-only installations can opt in before the first registration.
- This guide covers existing installations. Native cache, regional rebuild, workload installers, migration adapters and commerce sharding tools have been retired. Use the [V3 operations guide](k3s-v3.md) for current recovery and read routing.

## Native workflow

**Projects → New project → Native HA (Patroni)**
checks [placement, fault domains and connection budgets](ha-preflight.md).
Administrators can reserve ports and budget for 15 minutes, recheck all three Agents and download a credential-free database preview for isolated testing.
**Stage configuration** writes one verified preview file per runtime Agent. **Recheck files** reads all three back. Use **Clean up** before releasing the reservation or rotating node credentials.
For a new cluster plan, **Allocate resources** keeps the Manager port and capacity claims until explicitly released. It saves a stable scope and a credential-free configuration without starting a Server. See [persistent allocations](ha-preflight.md#持久分配).

The cluster preview includes **Nodes**, **Clusters** and **Backups**. Operators can prepare [Storage migration](ha-storage-migration.md) and [PostgreSQL 17 copies](ha-postgres-migration.md), or [restore a local recovery point and Manager snapshot offline](ha-region.md). After allocation, [create or resume a private cluster](ha-preflight.md#创建或续建私有集群). Production release remains gated.

Existing project backups still use the [online PostgreSQL backup helper](ha-postgres-migration.md#ha-在线基础备份策略). Keep the original administrative tools for any legacy workload already installed.

On a prepared experimental allocation, **Start or resume HA lab** starts the database, proxies, application replicas and private gateways. The cluster installer supports [optional Auth, Storage and Supavisor](ha-preflight.md#在新实验集群启用-authstorage-和-supavisor) via `--ha-app-services`. For maintenance, move upstream traffic away before using [Stop HA lab](ha-preflight.md#整组停服与恢复). Existing installations can [check their database roles](ha-app-service-upgrade.md) before enabling the extra services.

**Prepare server** reserves the slug and HTTP host and saves an immutable startup manifest with separately encrypted project keys. Review or download the manifest in [HA preflight](ha-preflight.md#准备-server-身份). You can [check all three application configurations or run an isolated PostgREST and Functions lab](ha-preflight.md#本地检查应用配置) using the downloaded allocation and manifest. You can also [run the three etcd members](ha-preflight.md#启停三成员-etcd) on a dedicated experimental allocation. Persistent etcd data prevents retirement even after shutdown. You can [initialize PostgreSQL 17 offline on seat A](ha-preflight.md#离线初始化-postgresql-17). You can then [start, verify and stop Patroni on seat A](ha-preflight.md#运行-a-席-patroni) on an arm64 lab host. You can [clone and manage physical standbys on seats B and C](ha-preflight.md#克隆和管理-bc-备库). With all three members healthy, [switch leadership to B or C and return to A](ha-preflight.md#计划切换和回切). Optional [private Envoy proxies](ha-preflight.md#私网双写入口) follow the writable database and verify SQL over TLS. You can [start private PostgREST replicas and Edge runtimes](ha-preflight.md#托管私网应用副本) per seat. You can [select or roll back trusted single-file and multi-file TypeScript functions](ha-preflight.md#私网函数版本管理) before starting applications. New function deployments [verify project JWTs](ha-preflight.md#函数鉴权与升级). Restart existing application seats to enable verification. [Managed private Envoy gateways](ha-preflight.md#托管私网-http-网关) can run on multiple application seats with shared and per-seat DNS names. Automatic failover and public application ingress remain disabled. On the three enrolled runtime Agents, you can [prepare and verify empty node workspaces](ha-preflight.md#准备节点工作目录) and [install and recheck short-lived etcd and PostgreSQL certificates](ha-preflight.md#下发-etcd-证书). Remove both before retiring the identity and releasing the allocation.
The five-step planner shows a draft summary and [per-seat connection budgets and resource headroom](ha-preflight.md#各席位容量明细). Preflight also estimates [reconnect batches](ha-preflight.md#重连预算) for database backends and pooled clients. The optional [retry comparison](ha-lab.md#同一次故障对比重试策略) measures the recovery delay and retry load of two client policies on one engine.

With native HA enabled, use [Create or resume private cluster](install.md#create-a-private-cluster)
for a fresh allocation. The installer keeps public cutover and production HA disabled.
See the [local validation report](../superpowers/specs/2026-12-13-local-ha-validation.md)
and the separate [independent-host acceptance checklist](ha-host-acceptance.md)
for the release criteria.
