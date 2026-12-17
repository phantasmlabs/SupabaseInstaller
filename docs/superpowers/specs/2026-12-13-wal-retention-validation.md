# P2 第三阶段 · 源库 WAL 保留与故障验证

2026-12-13 · [运维手册](../../operations/wal-recovery.md#按需保留源库日志) · [上阶段回放验证](2026-12-13-wal-recovery-validation.md) · [实施路线图](../plans/2026-12-12-supabase-deployment-modes-ha-dr-roadmap.md)

**结果**　两个 Supabase PostgreSQL 17 镜像均通过源库保留、并发积压、追赶、超过上限、源库删除后离线回放测试。每个镜像恢复并校验 80,000 条记录。独立的限额文件系统测试也证明，段或链头写满时不会提前确认 WAL。样本仅覆盖本机数据库。

## 选择与限制

| 路径 | 适用条件与本次决定 |
| --- | --- |
| 普通轮询 | 沿用既有安装和归档行为，不占用复制槽。只能采集源库仍保有的完整段。 |
| 持久物理复制槽 | 本次交付。管理员显式申请，要求源库已有正值的有限 `max_slot_wal_keep_size`。沿用现有加密文件格式和独立离线演练，不改全库参数。采集器仅对已同步到仓库的前缀调用[复制槽推进函数](https://www.postgresql.org/docs/17/functions-admin.html)。 |
| pgBackRest | 后续独立仓库与自动保留的候选。需要验证两版镜像内可用的归档命令、仓库授权、重启与旧归档迁移。异步归档可提高吞吐，但应专门演练推送队列超限导致的日志丢失。详见 [pgBackRest 使用指南](https://pgbackrest.org/user-guide.html)及[归档队列与保留配置](https://pgbackrest.org/configuration.html)。本轮做了方案评估，未安装或实测 pgBackRest。 |

物理槽不会把未采集的 WAL 变成异地副本。检查点可能使积压超限的槽失效，最后一个未封闭的段也可能随源机丢失。槽余量依据 [PostgreSQL 17 复制槽视图](https://www.postgresql.org/docs/17/view-pg-replication-slots.html)的 `safe_wal_size`，不能用作磁盘剩余量或固定恢复时长。

## 可复现测试

在已缓存下表两版镜像且允许 Docker 挂载测试临时目录的主机执行 `make test-database-backups`。本次在同一台 Docker Desktop 主机执行 `TMPDIR=/private/tmp make test-database-backups`。每轮使用随机 Compose 项目、独立 PGDATA、独立配置卷和测试密钥，不对外开放端口。参数变化仅发生在临时源库。

1. 创建基础备份，运行 `archive-wal --action enable`，确认源库没有新增槽。编译后的 CLI 执行 `protect`，确认仅私有签名绑定记录槽名。两版镜像在此测试配置下的初始 `max_slot_wal_keep_size` 都为 `512MB`。另测 `-1` 时拒绝创建，不产生新槽。
2. 封闭一段后临时移走测试仓库的 WAL 目录。采集失败期间，源库 `restart_lsn` 保持 `0/3000000`。恢复目录，重新打开仓库并调用后台采集，确认归档和槽同时推进至 `0/4000000`。随后按时间和 LSN 的离线演练都读到中间值 `222`。
3. 使用独立的第二份基础备份。暂停采集，4 个 PostgreSQL 客户端并发执行批量写入，每个事务插入 20,000 行。记录已刷盘位置，切段并执行检查点。确认槽位置未推进，随后一次后台轮询收齐 3 个已完成段。
4. 将测试源库的保留上限临时调至 32 MiB，继续写入并强制切段六次，执行检查点。直接查询源库确认 `wal_status=lost`。采集器报告 `gap` 和 `lost`，没有跳过缺段或自动新建槽，归档边界仍为 `0/9000000`。停用后，另建的无关物理槽仍在。
5. 移除测试源容器和 `db-config` 卷，利用已验证的前缀在隔离容器回放到第 3 步记录的位置。检查总行数、不同的 `(worker,n)` 组合数和与原计算值一致的载荷数，三者均为 80,000。第 4 步的后续行未进入恢复结果。

| 缓存镜像 | 4 个客户端批量写入耗时 | 估算可写余量，写入前 → 暂停末 → 追赶后，字节 | 离线恢复 |
| --- | ---: | --- | ---: |
| `supabase/postgres:17.6.1.136` | 650 ms | 553,648,128 → 503,316,232 → 553,647,880 | 80,000 行 |
| `public.ecr.aws/supabase/postgres:17.6.1.156` | 325 ms | 553,648,032 → 503,316,232 → 553,647,880 | 80,000 行 |

时间包括启动四个 Docker exec 客户端，样本只有四个写事务。数据用于核对积压和恢复正确性，无法据此推算生产 QPS、持续归档吞吐或两版镜像的性能差异。参见[双镜像集成测试](../../../apps/provisioner/internal/dbbackup/docker_integration_test.go)和[并发写入及恢复断言](../../../apps/provisioner/internal/dbbackup/wal_pressure_integration_test.go)。

## 仓库写满

[测试程序](../../../apps/provisioner/internal/dbbackup/wal_space_integration_test.go)在无网络、只读根文件系统的 Linux 容器内运行。仅挂载只读测试程序，使用 3 MiB 的一次性 tmpfs。子测试确认文件系统类型与限额后才写入。仓库使用实际的压缩、加密、同步和发布代码，源端确认使用可计数的模拟驱动。详见[写满故障注入](../../../apps/provisioner/internal/dbbackup/wal_space_linux_test.go)。

| 故障位置 | 结果 |
| --- | --- |
| 高熵日志段写入途中 | 发布失败，链头保持原位置，确认次数为 0。换用能放入测试文件系统的模拟数据后，重新读取同一段，成功确认一次。 |
| 段已同步，签名链头尚未写入 | 填满临时文件系统并确认收到 `ENOSPC`。链头写入失败，确认次数为 0。释放空间后重新认证已发布段，无需重读源文件，仅确认一次。 |

## 回归与后续验收

- [状态机测试](../../../apps/provisioner/internal/dbbackup/wal_slot_test.go)覆盖创建中断、绑定篡改、同名冲突、槽丢失、活跃槽、临时槽、逻辑槽、上限变更、确认失败与重试。普通采集与未配置备份的旧项目继续沿用原行为。
- Go 全量竞态测试、带集成标签的 vet、Go 构建和 Linux amd64 双服务交叉构建通过。Manager 与节点安装脚本、节点管理测试和双节点 TLS 路由回归通过。
- 前端 42 个测试文件共 427 项通过，类型检查和构建通过。Playwright 使用模拟 API 在 1360 和 390 像素宽度检查了 `0 B` 余量和长 LSN。移动页面自动从 `At risk` 更新为 `Lost`，旧数值消失，两种宽度均无横向溢出。
- 尚需验证持续高写入、独立故障域的仓库与主机、跨时间线、自动过期与告警、Storage 对象和 Functions 的协调恢复。现阶段没有生产 RPO 或 RTO 承诺，也没有自动切换。
