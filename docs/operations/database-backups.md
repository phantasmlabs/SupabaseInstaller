# 本机 PostgreSQL 备份与隔离演练

2026-12-13 · P2 预览 · [Ubuntu 安装](install.md) · [基础备份验证](../superpowers/specs/2026-12-13-database-backup-validation.md) · [WAL 归档与按目标演练](wal-recovery.md)

**本功能默认关闭。** 两种 Manager 模式都可以为本机运行的 PostgreSQL 17 项目手动备份。集群模式下，远端单机项目可选用所属运行时 Agent 的独立仓库。日常安装、升级和创建项目不会自动启用复制连接。手动验证后，可在备份扩展中启用[定时基础备份与告警](backup-schedule.md)，或通过[独立导出](isolated-recovery.md#独立导出)复制指定备份。

以下范围适用于 **Create backup**。如需连同本地 Storage、函数版本及运行配置一起保存，请在维护窗口按[本机恢复点手册](local-recovery-points.md)操作。该选项使用相同的仓库和独立密钥，不能接续 WAL 归档。可选的 Storage 元数据写入协调和[离线 JWT 核验](local-recovery-points.md#核对-jwt-身份)仅适用于本机恢复点。

| 数据库备份覆盖 | 需要另行保护 |
| --- | --- |
| PostgreSQL 数据库集群的物理基础备份、该次恢复必需的 WAL、`db-config` 配置卷（含 pgsodium 根密钥） | Storage 对象字节及版本、Functions 源码与环境、Manager 数据库及主密钥、JWT 签名材料、TLS 文件、外部服务配置、模板与镜像 |
| 加密归档、带签名的校验清单、离线校验、无网络启动演练。可另行启用已完成 WAL 段采集及按时间或 LSN 的隔离演练 | 尚未转存到独立仓库的 WAL、连续归档与恢复窗口保证、自动保留清理、完整 Server 异机恢复、业务切换 |

数据库可能包含用户数据、角色凭据和应用密钥。按敏感生产数据管理整个仓库、解密密钥、镜像和演练主机。**不要把本机唯一副本作为灾备方案。**

## 1. 准备仓库和独立密钥

选择支持文件锁、目录同步和原子重命名的专用文件系统，先确认挂载已就绪。新仓库使用专用空目录。仓库、密钥、代码仓库和 `PROJECT_ROOT` 使用分开的绝对路径，不使用软链接。以下命令用于首次创建，已有仓库应使用原来的密钥。

```sh
sudo install -d -m 0700 /srv/supabase-backups
sudo install -d -m 0700 /etc/supabase-manager/backup-keys
sudo sh -c 'umask 077; set -C; openssl rand -hex 32 > /etc/supabase-manager/backup-keys/database.key'
```

密钥是 32 字节随机数的 64 位十六进制文本。权限要求为目录 `0700`、密钥 `0600`。将密钥另行离线托管，记录对应仓库。丢失密钥后，Manager 主密钥无法解密这些备份。首次写入时会生成 `.repository-key-v1` 校验文件，防止同一仓库混用多把密钥。迁移整个可写仓库时保留此文件。单份备份可独立校验，无需该文件。更换密钥时请创建新仓库，保留旧密钥和旧仓库并分别验证。

## 2. 安装或升级并启用备份

在 Installer 仓库根目录运行，按实际环境替换域名和证书路径。升级沿用已保存的安装模式和仓库路径。

```sh
sudo ./scripts/install-supabase-manager.sh \
  --public-origin https://manager.example.com \
  --certificate-file /etc/nginx/ssl/cloudflare-origin.pem \
  --certificate-key-file /etc/nginx/ssl/cloudflare-origin.key \
  --backup-root /srv/supabase-backups \
  --backup-key-file /etc/supabase-manager/backup-keys/database.key
```

安装器仅把两个宿主机路径写进 `deploy/.env`。附加的 [Compose 文件](../../deploy/docker-compose.backups.yml) 只向 Provisioner 挂载仓库和只读密钥，不会自动创建缺失的挂载源。直接运行 Compose 时也要带上两个 `-f` 参数。单独使用基础文件重建 Provisioner 会关闭备份。

## 3. 允许指定本机数据库通过 Unix 套接字复制

先确认目标项目运行正常，数据库没有正在进行的变更。将 `bee` 换成项目 slug。仅宿主机管理员执行此命令。

```sh
sudo docker compose --env-file deploy/.env \
  -f deploy/docker-compose.yml -f deploy/docker-compose.backups.yml \
  exec -T provisioner /usr/local/bin/provisioner prepare-backup --slug bee
```

命令核对 Compose 项目、工作目录、数据库挂载、主库版本和认证文件路径，在数据库容器的 `/etc/postgresql/pg_hba.conf` 追加 `local replication postgres peer` 并重载。该规则限容器内同名系统用户通过 Unix 套接字使用，不开放网络端口。发现已有冲突的本地复制策略或无效规则时停止，请由 DBA 检查。重复运行不会重复追加。数据库容器被重建后，需再次确认并按需执行。停止使用时，管理员可移除本命令新增的这一行并重载配置。

## 4. 创建和检查备份

1. 登录 Manager，打开对应 Server 的 **Backups** 页面，选择 **Create backup**。可查看最近 50 个任务。同一项目重复提交相同范围的请求会返回正在执行的任务。不同范围同时提交时会提示冲突。运行时请等待任务完成后再改配置、重启、删除或部署函数。
2. 状态为 **Verified** 后展开 **View manifest**，保存备份 ID、镜像 ID、数据库系统标识、时间线、LSN 和 SHA-256。页面显示的是当次验证结果，后续移动或损坏文件不会自动更新历史。
3. 如需演练基础备份之后的数据库状态，尽快按[归档操作手册](wal-recovery.md)启用采集。创建备份本身不会自动开启或切换采集。需要源库保留时，还可由管理员单独[申请物理复制槽](wal-recovery.md#按需保留源库日志)。
4. 从仓库复制整个 `<backupId>/` 目录到独立故障域，保留 `database.tar.gz.enc` 和 `manifest.json`。已启用 WAL 时还要保留同一快照中的 `wal/head.json` 和全部加密段。另存原始 PostgreSQL 镜像和匹配平台的 Provisioner 可执行文件。按镜像 ID 核对镜像，避免同名标签指向另一版。保留期和空间巡检由管理员负责。

[pg_basebackup](https://www.postgresql.org/docs/17/app-pgbasebackup.html) 使用 `-X fetch`，在采集末尾收集这次备份需要的 WAL。高写入量时必须评估 WAL 保留能力，所需段被回收会使任务失败。每个仓库同时只接受一次基础备份写入。增量采集按项目单独加锁。备份和校验占用源库 I/O、仓库空间和 Docker 临时存储。预留至少一份解压后数据库大小的额外 Docker 空间，并留出 WAL 与演练写入余量。当前 Manager 单次任务超时为 45 分钟。

## 5. 在隔离主机上验证

准备 Docker、同平台的原镜像和本版本 Provisioner。在干净的演练主机上将备份放在 `/srv/restore-check/<backupId>/`，父目录权限设为 `0700`。独立取回密钥到 `/etc/restore-check/database.key`，权限设为 `0600`。无需启动原 Manager、连接源库或挂载生产目录。

```sh
# 也可以提前在同平台的构建机，从对应代码版本编译后复制二进制。
go build -o ./provisioner ./apps/provisioner/cmd/provisioner

export DATABASE_BACKUP_ROOT=/srv/restore-check
export DATABASE_BACKUP_KEY_FILE=/etc/restore-check/database.key
BACKUP_ID='替换为页面复制的备份ID'
./provisioner verify-backup --id "$BACKUP_ID"
./provisioner verify-backup --id "$BACKUP_ID" --drill
```

第一条验证命令检查清单认证码、密文摘要、分块认证、数据库系统标识和 [pg_verifybackup](https://www.postgresql.org/docs/17/app-pgverifybackup.html) 的文件与 WAL 校验。`--drill` 还在 `--network none`、无宿主目录挂载的临时容器中启动 PostgreSQL，确认恢复完成，执行读写后回滚，随后移除容器。Docker 存储中会短暂存在明文数据，应使用受控的隔离主机。成功以退出码 0 和 JSON 中的 `verified: true`、`drill: true` 为准，`elapsedMs` 仅表示本次命令耗时。两条命令都不接管流量、不替换生产数据库。

以上命令只检查基础备份。对带有 `wal/` 的副本，还要[逐段验证并指定演练目标](wal-recovery.md#在隔离主机上回放)。

## 6. 处理失败

| 现象 | 处理 |
| --- | --- |
| 仓库未启用 | 检查挂载、路径权限和密钥格式。核对 Provisioner 日志，避免向外发送密钥或原始环境文件。 |
| 复制失败 | 先检查当前容器是否已执行第 3 步，再核对复制连接数、WAL 保留和可用空间。仅支持单时间线、无额外表空间的 PG17 主库。 |
| 中途退出 | Manager 重启后继续排队任务。对已运行任务只按原 ID 查验成品，缺失时标记失败。不要把 `.partial-*` 目录当成可用备份。确认没有任务在写入后再由管理员清理残留。 |
| 校验或演练失败 | 检查目录是否复制完整、密钥版本、镜像 ID 及 Docker 空间。保留原始文件，选择另一个经过验证的备份。严禁把数据直接拷入运行中的 PGDATA。 |
| 同名项目无法新建 | 检查已有 PGDATA、运行代或 `db-config` 的归属。首次安装拒绝接管遗留资源。先保全和核验数据，不能用重试初始化代替恢复。 |

已申请物理槽时，在原库在线且仓库可用时先停用归档。删除项目不会清除独立备份。仓库中的文件可以由宿主机管理员删除，签名只负责发现篡改。如需防删除能力，另行使用具备不可变保留策略的存储。


## 远端节点仓库

每台运行时 Agent 分别准备独占仓库和密钥，沿用第 1 节的目录及权限要求。不要与 Manager 或其他节点共享可写仓库。已入网节点在原主机运行以下命令，保留最初的状态目录和项目根目录，并指定包含节点备份功能的新 Agent 镜像。

```sh
sudo ./scripts/install-supabase-node.sh start --runtime --image "$IMAGE" \
  --backup-root /srv/node-backups --backup-key-file /etc/supabase-manager/backup-keys/node.key
sudo docker exec supabase-manager-node /usr/local/bin/provisioner prepare-backup \
  --project-id "$PROJECT_ID" --slug "$SLUG"
```

首次 join 也可同时传入两个路径。升级时沿用原路径。启动检查要求镜像确认仓库可用，无法读取密钥或已有仓库密钥不匹配时拒绝替换。执行准备命令时使用 Manager 中的项目 ID 和公开 slug。该命令仅供主机管理员调用。项目安装完成、数据库运行且已应用配置后，在项目 Backups 页面发起手动备份，或按[调度手册](backup-schedule.md)配置定时基础备份。

Manager 通过节点的 mTLS 连接检查仓库能力、提交备份、核对重启前的任务和读取 WAL 状态。节点离线、凭据代次变化或项目归属不匹配时不会改用 Manager 所在主机。节点在归档中保存实际 Compose 名称，管理页面显示公开 slug。对本地文件后端可创建[节点本地恢复点](local-recovery-points.md)。备份完成后，主机管理员可按 [WAL 手册](wal-recovery.md)操作，将执行命令前缀换为 `sudo docker exec supabase-manager-node /usr/local/bin/provisioner archive-wal`，并使用该节点成功的数据库备份 ID。备份仍需同步到独立故障域。
