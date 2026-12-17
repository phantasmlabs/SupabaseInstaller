# 定时数据库基础备份与告警

需要按间隔为指定单机项目创建 PostgreSQL 基础备份时，可在 Manager 启用这个可选调度器。默认关闭。集群模式还支持已配置[节点仓库](database-backups.md#远端节点仓库)的远端单机项目。远端节点、HA 目标及缺少可信部署映射的项目均不会转到本机执行。

## 启用或停用

1. 按[数据库备份手册](database-backups.md)配置独立仓库与密钥，给每个目标项目准备本机复制权限。先从 **Backups → Create backup** 手动创建并检查一次已验证的基础备份，估算单次耗时、磁盘空间和数据库开销。
2. 从对应项目页面的 URL `/projects/<project-id>/backups` 或 **View manifest → Project ID** 获取项目 ID。不要用项目名称、slug 或备份 ID。
3. 在安装仓库的 `deploy/.env` 设置下方**一行**，替换项目 ID。JSON 两侧的单引号用于 Compose 环境文件。不要在这里放仓库密钥或数据库凭据。

```dotenv
MANAGER_BACKUP_SCHEDULE='{"projectIds":["project-id-a","project-id-b"],"intervalMinutes":1440}'
```

4. 在仓库根目录带上备份扩展文件重建 Manager。确认调用环境没有同名变量覆盖文件中的配置。下方命令适用于已经启用备份并运行 Provisioner 的安装。

```sh
sudo docker compose --env-file deploy/.env \
  -f deploy/docker-compose.yml -f deploy/docker-compose.backups.yml \
  up -d --no-deps --build --force-recreate --wait manager

sudo docker compose --env-file deploy/.env \
  -f deploy/docker-compose.yml -f deploy/docker-compose.backups.yml \
  logs --since 10m manager
```

5. 查看启动日志 `database backup schedule enabled`，核对 `project_count` 和 `interval_minutes`。项目的 **Backups** 页面保留原有任务记录。要停用时删除该行或使用空值，带相同的两个 Compose 文件重新创建 Manager。已入队的工作仍按原任务恢复流程处理。

只有 [docker-compose.backups.yml](../../deploy/docker-compose.backups.yml) 会向 Manager 注入该变量。没有独立的安装脚本参数。输入必须是一个 JSON 对象，最大 16 KiB，且只包含下列两个字段。配置不合法会拒绝启动 Manager。修正或移除变量并重建，不要修改仓库和密钥。

| 字段 | 约束 |
| --- | --- |
| `projectIds` | 1–64 个不同项目 ID，每个 ID 为 1–128 个英文字母、数字、下划线或连字符。没有通配符或自动加入新项目的选项 |
| `intervalMinutes` | 60–43200 的整数，所有选中项目共用同一间隔。1440 表示 24 小时 |

## 调度规则

- Manager 启动时先恢复已有操作。调度器一分钟后首次扫描，随后每分钟轮询。每轮最多为一个项目尝试入队，按列表轮换。已有任何备份在排队或执行时，自动任务等待。手动入口沿用现有并发规则。
- 按 Manager 记录的最近一次**已验证数据库基础备份的入队时间**计算下一次到期时间，手动与定时基础备份都计入。若没有已验证记录，首轮即可尝试。只跟踪项目 ID，项目同名重建后要更新列表。来源必须在本机运行、数据库已启用、配置修订已应用且没有冲突操作。
- 入队事务会再次核对最近一次基础备份的操作 ID 以及在途备份。手动备份在检查期间先完成时不会重复提交。调度读取保存的历史，独立于页面最近 50 条记录。重启后不会补齐所有错过的间隔。
- 已受理但失败的基础备份从入队起冷却至少一小时，再按到期条件重试。未入队的来源或仓库错误等待 15 分钟后重试。已持久化的任务在重启后继续参与计算，未入队的重试计时和日志抑制仅在当前 Manager 进程中有效。
- 计划按间隔尽力执行。长任务、项目数过多、资源不足或 Manager 停机会延迟执行。多项目场景应为所有任务总耗时预留足够间隔，监控仓库挂载与容量，在独立故障域另存并演练备份。

## 告警

告警写入 Manager 结构化日志，消息为 `database backup schedule alert`。使用 `code`、`project_id`、`operation_id` 和 `interval_minutes` 接入现有监控。没有关联操作时 ID 为空。相同项目、告警码和操作的一次持续异常每小时最多记录一次。启动和入队是信息级日志。当前未内置邮件、Webhook 或独立于 Manager 的监控，需另外监控 Manager 存活与日志采集。

| 告警码 | 建议检查 |
| --- | --- |
| `BACKUP_NO_BASELINE` | 尚无已验证的基础备份。首次配置也可能看到此告警，确认首次成功任务及清单 |
| `BACKUP_OVERDUE` | 上一份已验证备份的入队时间距今已超过计划间隔加 15 分钟，检查执行耗时、积压和仓库容量 |
| `BACKUP_LAST_FAILED` | 上次基础备份失败、取消或回滚，按操作 ID 查看对应任务。失败不会刷新最近一次成功时间 |
| `BACKUP_TARGET_UNAVAILABLE` | 确认项目 ID 仍有效，目标为可信本机单机项目 |
| `BACKUP_SOURCE_NOT_READY` | 检查 PostgreSQL、已应用修订和其他在途操作 |
| `BACKUP_REPOSITORY_UNAVAILABLE` | 检查 Provisioner 的备份功能、仓库挂载和密钥可用性 |
| `BACKUP_HISTORY_UNAVAILABLE` | 检查 Manager 数据库、系统时钟和清单完整性。历史不可核实时不会自动补建 |
| `BACKUP_QUEUE_UNAVAILABLE` | 检查 Manager 与数据库连接、操作队列及资源状态 |

## 恢复范围与保留

自动任务只创建原有数据库基础备份。它不暂停对象写入、不申请 Storage 表锁、不创建[本机恢复点](local-recovery-points.md)，也不会启用或切换 [WAL 归档](wal-recovery.md)。本机恢复点不会推迟计划内的基础备份。**不会自动删除任何备份、已发布任务、清单或归档段。** 手动规划容量和保留周期，删除前另行核对恢复链、复制槽与独立副本。备份通过历史校验后，后续仓库损坏、丢失或复制失败仍需通过独立校验和恢复演练监测。

## 离线保留审查

在独立终端中按[隔离恢复手册](isolated-recovery.md)设置仓库与密钥路径，使用同版本的 Provisioner。此操作只读取仓库，不需要 Docker 或连接源项目。下面的策略对每个配置修订至少保留最新 7 份普通基础备份，并保留最近 30 天内的普通基础备份。

```sh
./provisioner review-retention --project-id "$PROJECT_ID" --keep 7 --min-age-days 30
```

`--keep` 接受 1–10000，`--min-age-days` 接受 1–36500。程序核对签名清单，逐字节核对本项目的基础备份和资产密文摘要，并校验已提交的 WAL 链。大仓库需要安排读取窗口。发现签名错误、密文损坏、缺段或激活记录找不到基础备份时，整次审查失败。仓库目录中的其他项目不会出现在结果中。它只看得到当前磁盘上的清单，仍须和 Manager 历史核对是否整份丢失。

| `disposition` | 保留依据 |
| --- | --- |
| `hold_latest`、`hold_window` | 同一修订的最新份数或最近时间窗口 |
| `hold_local_point` | 整个本机恢复点始终保留 |
| `hold_active_wal`、`hold_wal` | 正在采集或仍附有 WAL 的基础备份始终保留 |
| `review_for_export` | 超出两项保留要求的普通基础备份，可优先[独立导出](isolated-recovery.md#独立导出)并实测恢复 |

审查以读取时点为准，不锁定后续任务。没有自动删除动作。导出后应再次确认独立副本的完整性、项目当前归档状态、恢复窗口及其他保留要求。

本地回归可运行 `go test -race ./apps/manager/internal/backups ./apps/manager/internal/config ./apps/manager/internal/store ./apps/manager/internal/httpapi`。测试使用临时 SQLite、模拟的 Provisioner 和本机测试服务。

## 逐份清理过期基础备份

只有 `review_for_export` 条目会返回 `pruneConfirmation`。它绑定该份签名清单、项目和保留策略。先将这份备份[独立导出](isolated-recovery.md#独立导出)，确认目标位于独立故障域、密钥已另行保存、Manager 任务已完成，且不存在另行要求保留的业务或审计记录。保留本次审查输出用于中断续作。暂停同一仓库的新备份和归档启用操作，准备原镜像及隔离数据库演练空间。

以下命令会删除指定源备份的数据库密文。只在确认该份数据可从独立副本恢复后执行。将 `CONFIRM` 设为对应条目的 `pruneConfirmation`，`COPY` 指向只包含这份备份的独立导出仓库。命令使用与审查时相同的源仓库和密钥环境，要求可访问 Docker。

```sh
./provisioner prune-backup --project-id "$PROJECT_ID" --id "$BACKUP_ID" \
  --keep 7 --min-age-days 30 --target "$COPY" --confirm "$CONFIRM"
```

命令持有源仓库排他锁，核对副本并执行隔离数据库演练，再次审查当前保留策略。发现恢复点、WAL 依赖、额外文件、硬链接、摘要变化或保留窗口不符时拒绝清理。仅处理一个 ID。工具检查路径及文件身份，物理故障域仍须由管理员确认。

清理先原子移入源仓库内的 `.pruned-备份ID`，再删除其中的数据库密文，保留签名清单以防重复采集。中断后保持独立副本可用，使用完全相同的命令和确认值续作。重复成功会返回 `releasedBytes=0`。不要删除保留的清单。Manager 历史记录继续表示当时成功的操作，后续恢复应使用独立副本。
