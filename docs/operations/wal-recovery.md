# 本机 WAL 归档与按目标恢复演练

2026-12-13 · P2 预览 · [基础备份与密钥管理](database-backups.md) · [按目标回放验证](../superpowers/specs/2026-12-13-wal-recovery-validation.md) · [保留与故障验证](../superpowers/specs/2026-12-13-wal-retention-validation.md)

**此功能默认关闭。** 单机和集群预览安装均可为本机 PostgreSQL 17 项目单独启用。管理员选择一份已验证的基础备份，采集器从下一段开始按顺序加密保存已完成的预写日志（WAL）。之后可以在无网络的临时数据库中，按事务时间或日志序列号（LSN）验证某一次恢复。演练结束即销毁临时容器，源库和业务入口保持不变。

**没有固定的数据丢失上限。** 普通采集不占用复制槽。管理员可[单独启用源库保留](#按需保留源库日志)，为采集积压争取时间。两种方式都不会更改 `archive_mode`、调整数据库保留参数或定时切段。低写入时，最后一段可能很久没有封闭。积压超出保留能力时，源库可能回收未采集的段。15 秒是轮询周期，不能据此承诺 15 秒的恢复点目标（RPO）。参见 [PostgreSQL 对完整日志序列的要求](https://www.postgresql.org/docs/17/continuous-archiving.html)。

## 启用与检查

只选择 **Create backup** 创建的数据库备份。使用[本机恢复点](local-recovery-points.md)的 ID 会被拒绝。数据库日志无法重建之后被覆盖或删除的文件，也无法还原之后发布的函数版本。

先按[基础备份手册第 1–4 步](database-backups.md)取得一份新的 **Verified** 备份。从 **Backups** 页复制备份 ID，尽快执行以下命令。命令在安装仓库根目录运行，适用于已配置独立仓库和密钥的本机 Provisioner。远端节点不支持此操作。

```sh
BACKUP_ID='替换为已验证的备份ID'
run_wal_archive() {
  sudo docker compose --env-file deploy/.env \
    -f deploy/docker-compose.yml -f deploy/docker-compose.backups.yml \
    exec -T provisioner /usr/local/bin/provisioner archive-wal \
    --id "$BACKUP_ID" --action "$1"
}
run_wal_archive enable
run_wal_archive status
```

- 首次启用会重新验证基础备份、现有归档链和源库身份。每个项目同时只绑定一份备份。创建新备份不会改变绑定，Provisioner 重启后自动恢复已启用的采集。首次采集失败时绑定可能已保存，请先运行 `run_wal_archive status`。
- 自动采集每轮并行处理至多两个项目，每项目每批最多 16 段，每轮最多四批。`run_wal_archive sync` 可以手动采集一批已完成的段，不会切段。遇到任务占用时稍后重试。
- 如需尽快封闭有新写入的日志段，DBA 可显式运行 `run_wal_archive switch`。这会请求源库执行 `pg_switch_wal()`，随后采集一批。上次切段后没有新 WAL 时该请求可能不产生新段。避免频繁切段，详见 [PostgreSQL 管理函数](https://www.postgresql.org/docs/17/functions-admin.html)。
- `run_wal_archive disable` 会尝试释放本项目申请的槽，停止后续采集并保留现有文件。源库不可访问或归属无法核实时，已配置槽的绑定会保留，命令返回失败。更换基线时先创建并验证新备份，再用旧 ID 停用，更新 `BACKUP_ID` 后立即启用并检查新链。新基线按需重新执行 `protect`。不要手工移动或拼接新旧链中的段。

**Backups → WAL archive** 只显示最近一次采集结果。首次启用后可刷新页面。`[startLsn, endLsn)` 表示已经收集的段范围，右端不包含在内。`checkedAt` 是采集检查时间，`lastArchivedAt` 是写入仓库的时间。两者都不能当作可恢复的最后事务时间。启用后请另行监控仓库空间、采集状态和异地副本。

| 状态 | 含义和处理 |
| --- | --- |
| `waiting` | 尚无可采集的完整段。检查写入情况，按需由 DBA 切段。 |
| `archived` | 上次检查时已收齐观察到的完整段。较早段的完整性还需离线验证。 |
| `lagging` | 还有已完成的段待采集。持续积压时检查写入量、磁盘和采集速度。 |
| `gap` | 发现缺段、回收、回退或链尾不符，采集器不会跳过。保留原件，若无法找回原始段，请改用新基础备份。 |
| `unavailable` | 无法核实源库或完成采集。检查容器、镜像、卷、时间线、仓库权限和剩余空间。 |
| `stale` | 超过 90 秒未更新。检查 Provisioner 和仓库，缺段告警优先保留。 |
| 状态读取失败 | 检查仓库和版本，核对项目与已成功的备份任务。历史记录仍可查看，勿把无法读取当作正常。 |

采集器只接收同一项目、镜像 ID、数据库系统标识和时间线的主库。当前支持 PG17 小端 64 位构建、16 MiB 段及 8 KiB WAL 块。换镜像或换时间线后请建立新基线。每段读取前后校验文件头，认证数据绑定基础备份、段名及前一段密文摘要。文件和带认证码的链头分别同步到磁盘后原子发布。采集时检查链尾，离线校验时逐段验证。

## 按需保留源库日志

适用于已运行 `enable` 的本机项目。先确认源库有可用物理复制槽、`pg_wal` 所在磁盘有足够空间，且 `max_slot_wal_keep_size` 为正的有限值。可由 DBA 在目标数据库执行以下只读检查。

```sql
SHOW max_slot_wal_keep_size;
SHOW max_replication_slots;
SELECT slot_type, active, restart_lsn, wal_status, safe_wal_size
FROM pg_catalog.pg_replication_slots;
```

当上限为 `-1` 或 `0` 时，新建请求会被拒绝。不要为了此次演练直接调整全库参数，它也影响其他复制槽。PostgreSQL 在检查点处理保留上限，实际磁盘占用可能更大。预估容量时，先以高峰 WAL 生成速率乘以要覆盖的中断时长，再为追赶和检查点留出余量。参见 [PostgreSQL 17 复制配置](https://www.postgresql.org/docs/17/runtime-config-replication.html)。

沿用上文的 `BACKUP_ID` 和 `run_wal_archive`。确认采集已经追上，日志段与仓库完整后执行以下命令。

```sh
run_wal_archive protect
run_wal_archive status
```

`protect` 会重新校验基础备份和已有的整条归档，完成一批采集后再创建持久物理复制槽。若还有积压，等待后台追赶或执行 `sync` 后重试。它仅覆盖新建槽时尚在源库的 WAL，无法补回历史缺段。重复成功执行只检查已有槽。重启后沿用已签名的绑定。普通安装、`enable` 和后台采集不会自行创建或重建槽。

采集器先把日志段和签名链头同步到仓库，再将槽推进至已提交的日志段边界。写满或中断时未提交的批次不会被确认。确认请求失败时，已归档文件仍可校验并在下次采集重试确认。数据库异常重启后，槽位置也可能退回上次检查点，详见 [PostgreSQL 复制槽管理函数](https://www.postgresql.org/docs/17/functions-admin.html)。

在 **Backups → WAL archive → Physical replication slot** 或 `status` 的 `wal.retention` 中查看结果。`limitBytes` 是源库配置，`restartLsn` 是仍需保留的位置，`safeBytes` 是 PostgreSQL 估算的额外 WAL 写入余量。段对齐等原因会使余量略高于配置值。请另行监控磁盘可用空间。[PostgreSQL 复制槽视图](https://www.postgresql.org/docs/17/view-pg-replication-slots.html)说明了各指标的含义。

| 保留状态 | 处理 |
| --- | --- |
| `reserved` | 最近一次检查时槽有效。仍需检查归档状态、更新时刻和异地副本。 |
| `at_risk` | PostgreSQL 报告 `unreserved`，或余量不超过配置的 20% 与 16 MiB 两者中的较大值。优先恢复仓库、检查空间和采集吞吐，谨慎使用手动切段。 |
| `lost` | 槽已失效、缺失或保留位置越过归档所需的段。先检查归档是否有 `gap`，保留并验证已有副本。发生缺段时从新的已验证基础备份重新开始。 |
| `unavailable` | 无法确认、创建中断或有限上限已取消。先核对源库、配置和日志。已建立的槽仍可确认成功写入的段。 |

如果仓库写满，先恢复可用空间并检查挂载与密钥，勿单独删除链中某段。执行 `sync` 并检查 `status`，核对归档边界、槽位置，最后在独立副本执行 `--wal`。仓库持续不可用时，源库仍然产生 WAL，超过限制后可能失效。发生 `lost` 后命令会报告失败，后台仍尝试顺序归档可读的段，不会自动跨过缺口。

### 停用与变更

- 只释放槽、保留轮询可运行 `run_wal_archive unprotect`。停止采集用 `run_wal_archive disable`。两者均不删除已存备份。移除仓库、删除项目、切换数据库镜像或时间线、降级至旧版 Provisioner 前，在原库在线时完成释放和核对。
- 只有本机签名绑定记录的随机槽才允许释放。不会删除正在使用、临时、逻辑或归属未确认的槽。槽已不存在时可以解除对应绑定。管理员不要手动复用该槽名。
- 如果创建期间进程退出或丢失确认，私有绑定 `.wal-<projectId>/active.json` 中的 `slot.pending` 可能为真。DBA 应核对绑定、数据库系统标识、时间线和源库槽记录。若同名槽存在，工具不会自动接管或删除。由 DBA 确认归属并处理后，再执行 `unprotect` 和 `status`。不要改写签名文件，也不要把私有绑定复制到另一套在线采集器。

## 复制到独立故障域

1. 记下 ID、镜像 ID、段数和 `endLsn`。优先从仓库的一致性快照复制整个 `<backupId>/`。没有快照时，可先切换到新基线，再复制停用的旧链。避免从正在改变的目录逐个复制。
2. 保留 `manifest.json`、`database.tar.gz.enc`、`wal/head.json` 和全部 `wal/<24位段名>.enc`。仓库根目录的 `.wal-<projectId>/active.json` 仅供在线采集使用，离线演练不依赖它。使用私有目录（`0700`），密钥单独托管（`0600`）。另存原镜像和匹配的 Provisioner。
3. 在副本上运行 `--wal`，核对返回的段数和边界与记录一致。签名能识别内容损坏，无法识别整份仓库被回退到早期有效快照。为 Docker 预留解压后的完整数据库、全部 WAL 和临时写入空间。仓库不自动清理，保留策略需覆盖基础备份及其整条链。

## 在隔离主机上回放

按[基础备份手册第 5 步](database-backups.md)准备 Docker、同平台同 ID 的本地镜像和可执行文件。先执行完整校验，再从后两条命令中选择一种目标。时间和 LSN 均为示例，须改为本次备份之后、在归档内有证据支持的目标。

```sh
export DATABASE_BACKUP_ROOT=/srv/restore-check
export DATABASE_BACKUP_KEY_FILE=/etc/restore-check/database.key
BACKUP_ID='替换为副本目录名'

./provisioner verify-backup --id "$BACKUP_ID" --wal
./provisioner verify-backup --id "$BACKUP_ID" --drill \
  --target-time '2026-12-13T02:00:00.123456+08:00'
./provisioner verify-backup --id "$BACKUP_ID" --drill \
  --target-lsn '0/3000128'
```

- `--wal` 验证基础备份及链头声明的所有段，不启动数据库。至少需要一段。普通 `--drill` 未指定目标时只演练基础备份。
- `--target-time` 使用带时区的 RFC 3339 时间，最多六位小数。`--target-lsn` 必须落在已采集的半开区间。两者互斥，均需带 `--drill`。采用包含目标的语义。按时间演练要有足够的后续日志让 PostgreSQL 判断停止位置。归档提前结束、目标不可达、任何已声明的段缺失或损坏均判为失败。详见 [PostgreSQL 恢复目标](https://www.postgresql.org/docs/17/runtime-config-wal.html#RUNTIME-CONFIG-WAL-RECOVERY-TARGET)。
- 仅在无宿主机挂载、无业务网络的临时容器中结束恢复并建立新时间线。确认数据库可写、测试事务已回滚并正常退出后才报告成功。命令不会把恢复结果写回生产库。
- 核对退出码 0、`verified: true`、`drill: true`、`target` 和 `replay`。`replayLsn` 是 PostgreSQL 实际回放位置，可能和请求的位置不同。`recoveryTimeline` 为临时库的新时间线。`lastTransactionAt` 是最后回放的提交或回滚时间，没有记录时省略，见 [PostgreSQL 回放状态函数](https://www.postgresql.org/docs/17/functions-admin.html)。`elapsedMs` 仅记录命令用时。

演练只覆盖数据库与配套 `db-config`。它不会还原 Storage 对象、Functions、Manager、入口证书或完整 Server，不能用于自动切换。
