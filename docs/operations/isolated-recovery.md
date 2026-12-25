# 从本机恢复点或数据库归档启动独立的 PostgreSQL

2026-12-13 · [恢复点准备](local-recovery-points.md) · [WAL 演练](wal-recovery.md) · [实施进度](../superpowers/plans/2026-12-12-supabase-deployment-modes-ha-dr-roadmap.md)

将 PostgreSQL 和原 `db-config` 恢复到 Docker 新卷，并在全新目录保存经签名的恢复回执。第一次启动完成读写核验就会停库。之后只需要恢复目录、该卷、原镜像和独立备份密钥即可再启动，无需原 Manager、原项目或备份仓库。

`restore-point` 处理 `scope=local` 的完整恢复点，同时提取项目文件。`restore-database` 处理仅数据库的基础备份，可按时间或 LSN 回放 WAL。若只需临时验证、不保留卷，使用 [verify-backup](wal-recovery.md)。两种持久恢复命令都不启动网关、Auth、Storage、Realtime、Supavisor 或 Functions，不下发项目、不切流。原项目的域名、邮件和存储配置可能仍在提取的文件里。禁止对提取目录运行 Compose 或将演练库接入业务网络。

## 准备

- 使用单独的可信演练机和本机 Docker Engine。预先放入清单对应的精确镜像 ID，禁止自动拉取替代版本。准备两份数据库副本、项目资产和恢复时临时文件所需的空间。
- 分别准备加密归档和独立备份密钥。仓库与目标父目录模式为 `0700`，密钥为 `0400` 或 `0600`，三者使用互相独立的路径。目标必须是仓库外不存在的绝对路径，父目录已存在且路径不经过符号链接，文件系统须能保留对象扩展属性。
- 使用此版本的 Provisioner 二进制，在未加载管理服务环境变量的独立终端运行。不要将密钥内容放在命令行。首次部署可在仓库根目录执行 `go build -o ./provisioner ./apps/provisioner/cmd/provisioner`。

```sh
umask 077
unset PROJECT_ROOT PROVISIONER_MODE MANAGER_TOKEN PROVISIONER_TOKEN
export DATABASE_BACKUP_ROOT=/srv/offline/archives
export DATABASE_BACKUP_KEY_FILE=/srv/keys/database.key
BACKUP_ID=replace-with-verified-local-point-id
TARGET="/srv/drills/$BACKUP_ID"
./provisioner restore-point --id "$BACKUP_ID" --target "$TARGET"
```

`restore-point` 在发布项目文件和创建持久恢复卷前，核验角色令牌、已有的非对称密钥组及恢复库中的 JWT 身份。新旧项目的登记和缺失证据处理见[核对 JWT 身份](local-recovery-points.md#核对-jwt-身份)。

成功输出 JSON，检查 `state=stopped`、`backup` 清单中的项目、修订、对象数与镜像 ID，以及 `identity` 中的 JWT 核对结果。保存 `recoveryId`、`container` 和 `volume`。目录中 `recovery.json` 由独立密钥认证，绑定原路径和新卷。`project/` 含可读的项目配置、对象和函数版本，按生产密钥保护。不要复制、改名或编辑回执。

## 持久恢复数据库及 WAL

沿用上面的独立环境、仓库和密钥设置，选择**仅数据库**的备份 ID。使用完整恢复点时不能单独回放 WAL，否则数据库会与对象和函数版本错位。以下命令三选一，示例时间和 LSN 需改为该备份已归档范围内的目标。

```sh
BACKUP_ID=replace-with-database-backup-id
TARGET="/srv/drills/$BACKUP_ID"
# 只恢复基础备份，忽略后续 WAL
./provisioner restore-database --id "$BACKUP_ID" --target "$TARGET"
# 或恢复至指定事务时间（含边界）
./provisioner restore-database --id "$BACKUP_ID" --target "$TARGET" --target-time '2026-12-13T02:30:00.123456Z'
# 或恢复至指定 WAL 位置（含边界）
./provisioner restore-database --id "$BACKUP_ID" --target "$TARGET" --target-lsn '0/52000A0'
```

指定时间或 LSN 时，先校验已签名的 WAL 链，再由无网络的 PostgreSQL 在新卷完成实际回放。预留完整解密 WAL 链所需的临时空间。目标不可达、缺段或回放未完成时不会发布恢复目录。成功结果包含 `format=isolated-database17-v1` 和 `state=stopped`。按目标恢复时还应核对 `pitr.target`、`pitr.archivedEndLsn` 和 `pitr.replay`。最后一项记录实际回放位置、新时间线和可用时的最后事务时间，回放位置可能落在请求 LSN 附近的记录边界。

数据库恢复不生成 `project/`，不核验项目 JWT、对象或函数。回放结束后清理临时 WAL 并还原启动配置。使用下方 `recovery-db` 操作同一卷，后续启动不再依赖仓库，也不会重复回放旧目标。

## 独立导出

也可先在能读取原仓库的可信主机上，将选定的备份导出到新目录。适用于已挂载且具备私有权限、文件同步和独占重命名语义的备份介质。运行时同样需要原始镜像和本机 Docker。下例中的 `DATABASE_BACKUP_ROOT` 和 `DATABASE_BACKUP_KEY_FILE` 应分别指向原仓库和原独立密钥。

```sh
./provisioner export-backup --id "$BACKUP_ID" --target "/mnt/dr-copy/$BACKUP_ID"
```

该命令仅复制签名清单、加密基础备份和对应的加密资产或 WAL 前缀。不会复制独立密钥、其他项目、采集器激活记录或未完成文件。已存在目标会被拒绝。命令会从复制后的文件启动一次隔离数据库演练，核对 WAL 链或本机对象目录，校验通过才发布。导出不额外检查 JWT 身份，启动持久恢复库时仍须通过该检查。

有 WAL 时以复制开始时观察到的已签名归档边界为准，后续归档不进入这份快照。空链、已知缺段、篡改或读取失败会终止导出。输出的 `segments` 和 `archivedEndLsn` 表示已导出的连续范围，不能据此断言已包含所有源库提交。到达目标主机后把 `DATABASE_BACKUP_ROOT` 设置为导出时指定的整个新目录，独立交付备份密钥，使用相同的备份 ID 重新验证。该目录为只读用途，不能接续在线归档。

## 增量同步到已挂载的仓库

沿用上面的独立终端和密钥设置，先在系统中确认挂载点确实指向预期的异地存储，父目录已设为 `0700`。每个备份 ID 使用一个独立目标。首次手动同步允许新建目录。不要把首次命令放进定时任务，挂载缺失时它可能在本机创建目录。

```sh
COPY="/mnt/dr-copy/$BACKUP_ID"
./provisioner sync-backup --id "$BACKUP_ID" --target "$COPY"
./provisioner sync-backup --id "$BACKUP_ID" --target "$COPY" --interval 5m
```

第二条命令在前台立即同步，成功后等待指定间隔（1 分钟至 24 小时）。每轮最多两小时，输出一条 JSON，`created` 表示新建，`copiedSegments` 只统计本轮新复制的 WAL 段。每轮复核基础备份和历史链，只补齐源仓库已有的完整段。源端仍需[持续归档](wal-recovery.md)。轮询期间目标目录消失或被替换、链不匹配或同步失败时退出，检查挂载和源端后再启动。不要手动删除已有进度。此方式依赖文件系统的锁、权限与原子发布语义，不直接连接 S3，也不替代独立的密钥保管。

## 保存演练历史

在独立终端把 `DATABASE_BACKUP_ROOT` 指向待验证副本，使用已有、由当前用户独占的 `0700` 目录保存记录。记录目录和仓库必须互不包含。

```sh
DATABASE_BACKUP_ROOT="$COPY" ./provisioner verify-backup --id "$BACKUP_ID" \
  --drill --history-dir /srv/drill-history
```

可追加 `--target-lsn` 或 `--target-time` 验证回放。每次正常结束的演练单独写入 JSON，含备份 ID、开始时间、耗时、检查选项、结果和成功时的指定目标。失败只记通用错误。参数或目录检查未通过、进程被强制终止时可能没有记录。写记录失败会返回错误，即使恢复操作已完成。记录用于本地排查，不能作为签名回执。

## 比较两份恢复点中的对象

在前述独立终端将 `DATABASE_BACKUP_ROOT` 指向包含两份本机完整恢复点的同一仓库。两份恢复点须属于同一项目和同一个数据库系统。准备好对应镜像和隔离恢复空间。

```sh
./provisioner compare-objects --from "$OLDER_ID" --to "$NEWER_ID"
```

命令按指定方向比较，不自动按时间排序。依次隔离恢复并校验数据库目录记录和文件，任一份失败就不输出统计。返回两份 ID 和 `added`、`changed`、`deleted`、`unchanged`，不输出对象名或内容摘要。同一桶和名称下版本、文件摘要或扩展属性变化均计作修改。仅能看到两个时点的净变化，无法还原中途被撤销的写入。

## 核对并停库

对于新版恢复回执，先在停库状态执行 `verify`。该动作只读挂载恢复卷，核对 PGDATA 身份、停机状态、角色标记和 `db-config` 文件摘要，不启动 PostgreSQL。成功时返回 `stopped`。运行中的卷会被拒绝。旧回执没有 `configSha256`，仍可执行 status、start 和 stop，但不能执行 verify。校验不覆盖数据库逐页完整性。

```sh
unset DATABASE_BACKUP_ROOT
./provisioner recovery-db --action verify --target "$TARGET"
./provisioner recovery-db --action status --target "$TARGET"
./provisioner recovery-db --action start --target "$TARGET"
# 使用上一步返回的容器名，只连接容器内 Unix 套接字
docker exec --user postgres "$CONTAINER" psql -X -w -h /tmp -U supabase_admin -d postgres \
  -c 'SELECT system_identifier, pg_is_in_recovery() FROM pg_control_system()'
./provisioner recovery-db --action stop --target "$TARGET"
```

每次启动前检查卷归属、恢复标记、物理系统标识、PG17 版本和数据库根密钥是否改变。运行容器用 `--network none`，没有业务端口、宿主机绑定挂载或 Docker 套接字。禁用 TCP、外发归档和逻辑订阅工作进程，仅预加载 pgsodium。探针核对读写能力时回滚临时表事务。重复启动或停止不分配新卷。`status` 会检查实际运行情况，失败时退出码非零，不推断已停止。

拒绝已有目标、签名错误、密钥错误、归属冲突或不兼容的归档。核验失败不会覆盖现有路径。发布前会尝试清理本次创建的资源，宿主机掉电、进程被杀或 Docker 断连时应检查父目录下的 `.restore-point-*` 和带 `io.supabase-installer.recovery` 标签的残留。若目录已发布，先用 `status` 核实结果。禁止直接删除无法归属的卷。已发布的恢复目录和卷由管理员保留，确认已停库、演练结束且数据不再需要后，按照记录逐一核实卷名与标签再清理。

## 本机验收

`SBI_TEST_BACKUP_IMAGE=public.ecr.aws/supabase/postgres:17.6.1.156 go test -tags=integration -count=1 -run '^TestPersistentPITRDocker$' ./apps/provisioner/internal/dbbackup` 使用本机缓存镜像。独立数据库恢复测试移除源容器和配置卷后，基础备份读到 1437，时间与 LSN 回放均读到中间提交值 222，未包含后续的 999。三种恢复在移走导出仓库后各重启两次并复核。不可达时间和重复目标目录均被拒绝。

`make test-isolated-recovery` 使用两个已缓存的 Supabase PostgreSQL 17 镜像和临时项目。2026-12-13 在同一 Docker Desktop 上移除源容器及配置卷后，从新仓库与密钥副本开始计时，至恢复目录发布并首次停库结束。

| 镜像 | 耗时 | 核对结果 |
| --- | ---: | --- |
| `supabase/postgres:17.6.1.136` | 4,938 ms | 已通过 |
| `public.ecr.aws/supabase/postgres:17.6.1.156` | 4,713 ms | 已通过 |

样本为两条 RLS 用户记录、一个 22 字节文件及一个含回滚版本的函数。移走归档后重启，核对原根密钥、RLS 和新增写入持久性。模拟密钥改变后拒绝启动，再换回原密钥确认数据完好。读取对象使用真实 Storage 文件适配器，macOS 绑定挂载不支持 Linux 扩展属性时通过临时 Linux 文件系统转送字节和属性。函数版本分别执行 HTTP 调用。未做业务规模、跨机拷贝或原地域断开的计时，上表不能用于推算生产恢复时间。

## 跟随项目同步新备份

在备份机上确认异地文件系统已挂载，并预先建立当前账号独占的 `0700` 项目目录，末级目录名必须等于项目 ID。沿用 `sync-backup` 的仓库、密钥、隔离环境和镜像要求。

```sh
./provisioner sync-project --project-id "$PROJECT_ID" \
  --target "/mnt/dr-copy/$PROJECT_ID" --interval 5m
```

每轮发现已发布的数据库备份和本机恢复点，逐一独立验证，追平各自的已封闭 WAL 前缀。新 ID 无须修改定时参数。恢复时将 `DATABASE_BACKUP_ROOT` 指向 `/mnt/dr-copy/$PROJECT_ID/$BACKUP_ID`。省略间隔只运行一次。项目目录缺失、轮询期间目录被替换或某一项验证失败，命令退出并保留之前成功发布的副本。失败后核对挂载和日志再重启。命令不删除历史版本，也无法证明挂载的物理故障域，请独立核对存储位置和保留窗口。

## 汇总各节点演练历史

在汇总机上按节点分别只读挂载上述演练记录目录。目录须由执行用户独占，权限 `0700`，记录为原始 `0600` 文件。无需接入 Manager、备份仓库或密钥。

```sh
./provisioner drill-history --source node-a=/mnt/drills/node-a \
  --source node-b=/mnt/drills/node-b
```

输出按开始时间倒序排列的 JSON，包含节点别名、备份 ID、耗时、核验范围和成功状态。单次最多汇总 128 个来源和十万条记录。无法读取或格式异常时整次失败，避免把部分历史当成完整结果。别名由管理员指定，记录未经签名，不能用于授予写权限。

## 在线核对本地对象

在运行项目的主机执行，沿用备份仓库和密钥设置。使用当前模板、镜像和配置代次对应的已签名备份 ID。需具备读取项目文件和访问本机 Docker 的权限。不要传入服务模式或 Manager 和 Provisioner 令牌。

```sh
PROJECT_ROOT=/opt/supabase-manager/projects ./provisioner check-live-objects --id "$BACKUP_ID"
```

命令核对项目身份、数据库系统 ID 和容器，读取当前 PostgreSQL 的只读快照，与两次文件扫描比对对象版本、大小、内容校验值和属性。成功只输出项目、备份 ID、检查时间、对象数与总字节数。配置发生变化、对象正在变动或目录不匹配时，退出失败并隐藏对象名。仅适用于本地文件后端。检查期间不暂停写入，结果仅代表采样时的一致性，不能代替协调恢复点或异地恢复演练。
