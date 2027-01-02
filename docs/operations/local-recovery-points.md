# 本机恢复点的创建和离线核验

2026-12-13 · P2 预览 · [数据库备份准备](database-backups.md) · [对象与函数验证](../superpowers/specs/2026-12-13-local-recovery-point-validation.md) · [写入协调与身份核验](../superpowers/specs/2026-12-13-storage-coordination-validation.md)

需要同时保留 PostgreSQL、本机 Storage 对象和 Functions 时，在维护窗口选择 **Create local recovery point**。这个选项使用已有的备份仓库和独立密钥。默认安装不启用备份。项目所在节点须单独配置仓库和密钥，且页面显示可创建本机恢复点。

| 需要保护的内容 | Backups 页面操作 | 适用边界 |
| --- | --- | --- |
| PostgreSQL、`db-config` 和本次启动所需的 WAL | **Create backup** | 可另行启用 [WAL 归档及按时间或 LSN 演练](wal-recovery.md) |
| 上述数据库内容、本地文件对象、函数及运行配置 | **Create local recovery point** | 每次完整采集，只能核验这一次的状态。不能从该 ID 启用 WAL、物理槽或按目标回放 |

**先暂停对象上传、覆盖、删除和直接文件写入。** 使用独立本地对象卷和专用 systemd 服务组的站点，可以通过[自动排空与恢复点采集](capture-local-point.md)完成停写、提交、核验和恢复。 可以另外勾选数据库元数据写入协调。该选项不会关闭 Storage 服务或阻止写入文件。无法确认文件写入者都已排空时，不应把这次采集当作一致的业务恢复点。单机磁盘损坏仍可能同时丢失源数据和仓库，必须另存独立副本。

## 创建前

1. 按[数据库备份手册](database-backups.md)的第 1–3 步准备仓库、独立密钥和本地复制连接。确认 Manager、Provisioner 和 Web 已升级，数据库运行正常，配置已应用，密钥轮换、函数部署等操作已经结束。
2. 仅支持项目所在节点的本地文件后端。此入口不能采集 S3、AWS S3 或 R2 上的对象。已关闭 Storage 时，若磁盘或目录表仍有对象，采集将失败。
3. 预留一次全量备份的仓库空间和至少一个临时 PostgreSQL 实例的 Docker 空间。预估两次源文件读取、归档及隔离校验的用时。Manager 单次任务上限为 45 分钟。当前限制为 100,000 个常规文件、64 MiB 私有清单，以及合计 16 MiB 的项目元数据、环境文件和函数版本记录。
4. 在所有入口暂停上传、覆盖、删除，以及会修改对象、函数目录或运行配置的后台任务。等待在途请求和分段上传结束。未启用协调时也要手动排空对 `storage.objects` 和 `storage.buckets` 的直接写入。业务需要跨表一致性时还要暂停相关应用事务。保持 PostgreSQL 运行，直至备份任务结束再开放文件写入。

## 选择是否协调元数据写入

**Coordinate Storage metadata writes** 默认不勾选。该选项只在本地文件 Storage 已启用且两端均支持时出现。启用前确认客户端可以容忍元数据写入等待或超时。若采集耗时可能超过 5 分钟，请手动排空全部写入后使用原有的本机恢复点流程。

1. Provisioner 先完成文件预扫描，再在源 PostgreSQL 17 中开启独立事务，为 `storage.buckets` 和 `storage.objects` 申请 `SHARE` 表锁。单次等待锁的超时为 5 秒，整条加锁语句上限为 8 秒。已有写入未完成时任务可能失败，不会中止业务连接。
2. 在数据库物理采集和本机文件封存期间，这两张表的普通读取仍可进行。写入会等待，客户端设置的超时可能先触发。其余表不由该任务加锁，涉及这两张表的跨表事务也可能等待。数据库连接、镜像、项目路径、系统标识和锁状态都要保持一致。
3. 每 3 秒检查一次连接和持锁状态。事务上限为 5 分钟，事务内空闲上限为 15 秒。完成时再次核对并回滚事务，随后才启动隔离验证。撤销或断开时会尝试释放锁，数据库超时可清理失联会话。锁丢失、控制连接中断或无法确认回滚时均不发布恢复点，也不会自动降级。没有持久化触发器或权限修改。
4. 遇到协调错误，先检查长事务、Storage 迁移状态和数据库可用性。仅支持两张标准持久化普通表。待冲突消失后重试，或在手动排空全部写入后重新创建未勾选的恢复点。

## 创建和检查

1. 打开 Server 的 **Backups**，选择 **Create local recovery point**，按需勾选 **Coordinate Storage metadata writes**，阅读范围和停写要求后点击 **Create recovery point**。取消不会提交请求，也不会保留勾选状态。
2. 等待状态变为 **Verified** 或失败。相同项目、相同范围及相同协调选项的在途请求复用同一个任务。其余请求需等待当前任务结束。管理 API 的 `POST /api/projects/{id}/backups` 使用 `{"scope":"local","coordinateStorage":true}` 明确启用协调，前提是 GET 返回 `storageCoordinationEnabled=true`。`{"scope":"local"}` 保持原有手工排空流程。空请求体及 `{}` 继续创建数据库备份。
3. 展开 **View manifest**，保存 ID、配置版本、数据库镜像 ID、系统标识、时间线、LSN、两份密文摘要、对象数及字节数和托管函数数。启用协调时，`storageLockMs` 为确认加锁到确认回滚的时间，单位为毫秒。已验证表示创建当时的校验结果。副本迁移后仍须重新验证。
4. 将整个 `<backupId>/` 目录复制到独立故障域，保留原目录名。另行保管备份密钥、按 ID 核对的同平台 PostgreSQL 镜像和匹配版本的 Provisioner。单份副本不依赖原仓库的 `.repository-key-v1`，只用于读取。

| 文件 | 内容 |
| --- | --- |
| `manifest.json` | 带认证码的项目、数据库和资产摘要。对象键、函数源码和环境值不在公开清单内 |
| `database.tar.gz.enc` | 物理基础备份、必要 WAL 和 `db-config` |
| `local.tar.gz.enc` | 加密私有清单、`project.json`、模板快照、当前运行配置、本地对象与扩展属性、函数文件及托管发布与回滚记录 |

Provisioner 对项目加维护锁，在数据库采集前后分别计算文件摘要，检查目录、当前运行版本、模板及函数发布状态。随后启动隔离数据库，逐项比对恢复出的 `storage.objects` 与对象路径、版本、大小、MD5 ETag、类型、缓存和编码属性。文件完整性另用 SHA-256 和认证加密核验。两份密文通过备份 ID、项目和数据库密文摘要绑定，全部通过后才发布目录。检测到漂移、缺失文件、多余对象、未知对象属性、链接或未完成的发布时不发布恢复点。双次扫描无法排除两次读取之间发生后又撤销的写入。

## 在独立主机核验和提取

在干净的隔离主机上准备 Docker 和原 PostgreSQL 镜像。关闭业务网络，不挂载生产目录。将副本放在 `/srv/restore-check/<backupId>/`，父目录权限为 `0700`。从独立渠道取回密钥到 `/etc/restore-check/database.key`，权限为 `0600`。使用匹配版本的 Provisioner 二进制，构建示例见[数据库备份手册](database-backups.md)。无需原 Manager 或其主密钥。

```sh
export DATABASE_BACKUP_ROOT=/srv/restore-check
export DATABASE_BACKUP_KEY_FILE=/etc/restore-check/database.key
BACKUP_ID='替换为本机恢复点ID'
./provisioner verify-backup --id "$BACKUP_ID"
```

本机恢复点的校验会启动一次无网络、无宿主目录挂载的临时 PostgreSQL，执行读写回滚及对象核对。成功时命令返回 0，输出 `verified=true`、`drill=true` 和 `backup.scope=local`。临时库随后销毁。命令不会启动项目服务、执行用户函数或留下解包后的项目目录。

### 核对 JWT 身份

**升级 Installer 后，Manager 会在启动时自动检查已有的本机或远程独立部署，无需重新应用配置。** 新项目仍在安装时登记。远程节点须先升级 Agent，校验绑定的节点凭证、安装记录和物理目录。HA 与 K3s 的触发条件见[数据库身份迁移与恢复边界](../audits/database-identity-upgrade.md)。它不会主动启动停机项目，不重建容器，也不递增配置版本。

Manager 使用加密存储里的项目密钥生成校验值。Provisioner 核对当前运行配置中的数据库密码、JWT 密钥、角色令牌和已有的非对称密钥组，再确认容器、数据目录、配置卷归属、数据库系统编号及旧版身份设置。全部匹配后，首次登记才会将绑定项目 ID、部署 slug 和 PostgreSQL 系统编号的 HMAC-SHA256 写入数据库设置 `sbi.jwt_binding_v1`。项目元数据记录 `backupSystemId`。若数据库写入后进程中断，下次启动会核对已有值，完全匹配时补齐元数据。

对于已登记的本机独立部署，启动扫描还会检查历史轮换记录和落后的运行时修订号。只有 Manager 当前已应用配置、部署目标、成功操作与 Provisioner 回执一致，且函数变量、数据库密码登录和已有身份绑定全部通过时，才允许对齐运行时修订号。清除旧的 `db-rotated` 记录还要求两端都能证明该次轮换已回滚，之后成功部署的运行代次与轮换涉及的两代均不同。扫描不会重置密码或创建新的配置修订。

修复前会在项目的 `.manager-runtime/pre-identity-*.json` 保存原始元数据副本。副本仅用于核对和受控恢复，不能代替数据库备份。远程节点、HA 和 K3s 保留各自的校验流程，不自动改写这些历史记录。若清理工作区返回 `WORKSPACE_ROTATION`，请核查轮换状态与下列日志，勿直接删除轮换记录。`WORKSPACE_BUSY` 表示有操作正在占用工作区。

在 Manager 日志中按 `project_id` 查看结果。

- `verified historical runtime metadata repaired` 表示已保存原始副本并修复本机运行时元数据。

- `database backup identity verified` 表示验证通过。可创建新恢复点并执行离线演练。
- `backup identity migration deferred` 表示项目繁忙或数据库暂不可用。待处理项目每分钟复查一次。停机项目等到正常启动后再检查。
- `backup identity migration stopped` 表示该项目无法通过核验。本次启动期间不再自动尝试该项目。先核对 Manager 密钥、运行配置、容器挂载和数据库来源，解决冲突后重启 Manager 复核。不要手工填写绑定、删除登记记录或补写 JWT 明文。

创建或重试本机恢复点时，必须在隔离的物理副本上通过身份核验。旧备份可使用原有的 `app.settings.jwt_secret`。新库使用数据库绑定值。两者同时存在时必须全部匹配，已登记的项目也不能退回只检查旧设置。已登记的数据库实例变化、绑定缺失或冲突都会阻止重新应用配置，请先核实项目、原始卷和 Manager 密钥。

如果历史归档两项证据都没有，不能仅凭归档中的环境文件证明数据库身份。`restore-point` 和 `--check-identity` 会拒绝该归档。请保留原件，从可信源库重新登记并备份，或使用另一份有数据库证据的恢复点。普通数据库备份和 PITR 的范围不变。

在未设置 `PROJECT_ROOT` 和 `PROVISIONER_MODE` 的独立演练环境，可增加一次身份核验。此操作只接受本机恢复点，必须配合 `--drill`，不能与 WAL 回放目标混用。

```sh
./provisioner verify-backup --id "$BACKUP_ID" --drill --check-identity
```

成功时 `identity.legacyRolesVerified` 和 `identity.databaseJwtMatched` 都为 `true`。工具核对已保存的 `anon`、`service_role` 两个 HS256 令牌的签名、角色和有效期，再用本次演练生成的随机值核对运行环境与恢复库中的身份凭据。存在非对称密钥组时还会核对其完整性、公私钥配对及 ES256 角色令牌签名。`identity.asymmetricBundle` 的值为 `verified` 或 `absent`，后者表示归档内没有该组非对称材料。若项目原本使用非对称密钥，必须确认结果为 `verified`。

结果不返回密钥、令牌或核对所用摘要。该检查无法证明所有历史用户会话、外部 OAuth、TLS、Manager 中未下发的密钥或网关路由都可恢复。历史 **Verified** 记录和普通文件核验结果不能替代本次身份核验。

### 提取项目资产

如需检查对象和函数内容，先在仓库外准备支持 `user.supabase.*` 扩展属性和独占重命名的私有文件系统。父目录必须存在且不经过软链接，目标须为全新绝对路径。只在没有设置 `PROJECT_ROOT` 和 `PROVISIONER_MODE` 的独立演练环境执行。以下命令要求身份核验通过后才提取。单独使用 `--drill --extract-assets` 仍可执行原有的资产提取流程。

```sh
umask 077
install -d -m 0700 /srv/isolated-check
./provisioner verify-backup --id "$BACKUP_ID" --drill --check-identity \
  --extract-assets "/srv/isolated-check/$BACKUP_ID"
```

成功还应看到 `assetsExtracted=true`。检查 `volumes/storage`、`volumes/functions`、`.manager-template/files` 和 `.manager-runtime/current`。目标存在时命令会拒绝覆盖。这个目录包含**明文敏感配置和对象**，按生产密钥级别限制访问，演练结束后依照本地数据处置流程清理。中途异常退出时也要检查目标父目录中残留的 `.local-recovery-*`。不要直接在此目录执行 Compose，配置可能仍指向生产域名和外部服务。

### 独立副本和可重启的演练库

使用 [导出与独立恢复](isolated-recovery.md) 将加密恢复点复制到新仓库，或从已验证的副本创建一个可在源项目和归档离线后继续重启的隔离 PostgreSQL 卷。数据库首次核验后自动停库，命令不激活业务入口。

## 适用限制和失败排查

- 新项目的本地文件前缀默认为 `stub`。旧项目重配时，空目录可修正旧空前缀，非空目录沿用已知前缀，不移动对象。无法判定非空目录旧布局时停止重配。恢复点按当前配置和实际租户路径核对，手工布局可能被拒绝。不要为了通过校验而手工改名或删除文件。
- 每次只保存当时存在的完整对象。覆盖或删除前的内容须从更早的独立恢复点取回。缺少历史恢复点时无法重建旧版对象。当前不支持非标准路径、复合 ETag、未完成上传或丢失必需扩展属性的对象。核对失败时检查写入者、后台清理、剩余版本、文件系统扩展属性及数据库记录，修复原因后重新采集。
- 默认恢复点只保存已发布的运行环境和项目文件。下节提供独立的项目凭据、TLS 和入口补充包。Manager 数据库与主密钥、外部对象或服务、镜像本体和全量历史仍需分别保护。
- 提取命令只写出项目资产。它不会导出可接管的 PGDATA、重建 Manager、开放端口或切换流量。整实例异机恢复、跨区域复制、自动故障切换和持续可恢复窗口仍待验证。

## 加密补充项目密钥、TLS 和入口配置

在同一维护窗口内保持配置与密钥冻结。准备与恢复点对应的项目 ID、备份 ID 及专属 `0700` 目录。目录中放置由当前账号独占的 `0600` 普通文件 `cert.pem`、`key.pem`、`ingress.conf`，分别为站点证书链、对应私钥和该项目的 Nginx 配置。使用实际的单项目配置，每个 `server_name` 指令单独占一行且只包含项目域名。不要使用符号链接。每个文件最多 1 MiB。

在 Manager 受控环境中使用原有 `MANAGER_DATABASE_PATH` 和 `MASTER_ENCRYPTION_KEY`，另准备独立保管的 32 字节随机恢复密钥，以 Base64 编码通过标准输入提供。导出工具只读访问 SQLite。它在同一快照内检查成功的恢复点、项目和配置代次，再解密所有已保存的项目密钥，包含尚未下发的值。项目存在进行中的任务、项目密钥在备份入队后更新、证书与私钥不匹配或域名不符时拒绝导出。资产包最大 16 MiB。密钥、证书与入口配置均不出现在命令输出中。

```sh
./manager backup-project-assets "$PROJECT_ID" "$BACKUP_ID" \
  /srv/private/bee /srv/export/bee-assets.enc < /srv/keys/bee-assets.key
```

将新生成的密文单独复制到异地，和对应的数据库及对象恢复点一起管理。恢复密钥与密文分离保管。在隔离主机无需原 Manager 和主密钥即可执行下列命令。密文文件需由当前用户独占，权限 `0600`。目标目录必须不存在。

```sh
./manager restore-project-assets "$PROJECT_ID" "$BACKUP_ID" \
  /srv/export/bee-assets.enc /srv/restore/bee-assets < /srv/keys/bee-assets.key
```

先验证项目和备份身份、密文、证书与私钥配对，再将文件发布到新的 `0700` 目录。目录含三份入口文件、恢复点证据 `backup.json` 和按密钥种类映射到 Base64 值的 `project-secrets.json`。按明文敏感数据保护该目录。核对恢复点摘要、证书链、有效期及配置路径后才可另行执行切换。命令不启动业务、不写入 Manager，也不替代[完整控制面备份](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-region.md)、外部对象版本保护和源站隔离。
