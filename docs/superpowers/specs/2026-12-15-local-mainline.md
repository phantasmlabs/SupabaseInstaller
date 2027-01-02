# P0–P6 本机功能验收

[原路线图](../plans/2026-12-12-supabase-deployment-modes-ha-dr-roadmap.md) · [实验依赖](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-lab.md) · [独立主机清单](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-host-acceptance.md)

## 范围与执行顺序

使用单台 arm64 Docker Desktop、临时项目、合成数据和回环 Agent。每个实验独立创建资源。先并行运行代码回归、安装脚本、控制面和数据恢复，再按资源占用错峰运行容器实验。以进程退出码、各用例状态和清理结果为准。失败重跑单独记录。未启用的可选用例不计入通过。

| 范围 | 运行入口 | 关键判据 |
| --- | --- | --- |
| 全局 | `go test -count=1 ./...`、Web 全套、`make lint build` | 重新执行 Go 测试，前端交互、类型检查和构建成功 |
| P0–P1 | 安装脚本、`scripts/run-acceptance.sh`、`make test-node-routing` | 临时单机项目配置与回滚、日志隔离、双向 TLS 路由与节点身份 |
| P2 | `make test-database-backups test-local-recovery-points test-isolated-recovery` | 两版 PG17 的密文、WAL、指定恢复时间和日志位置、Storage 一致性、离线重启 |
| P3–P4 | `make test-ha-stage-linux test-ha-staged-bootstrap test-ha-workspace test-ha-lab test-ha-reconnect`、Go integration | 三成员 etcd、引导失败重试、重载证书、旧主重入、写入口与重连 |
| P5 | `make test-ha-workloads test-replica-lab test-replica-rollout test-session-lab test-session-failover`、单例守卫与应用容器 | 副本切换、连接恢复、任务排他、旧凭据失效和升级回退 |
| P6 | `make test-ha-delivery test-lab-guards` | 迁移与回退、异地包、恢复顺序和拒绝不安全操作。云端接口使用测试替身 |

所有带 HA_CACHE 的目标使用已核对哈希的离线依赖，每个 HA_REPORT 使用不同的新路径。未运行容量基准、峰值压测和独立主机演练。单机共享内核、磁盘及网络，无法据此承诺故障域隔离、跨地域 RPO/RTO 或生产容量。

## 本轮结果

- 全量 Go 回归通过，70 个包有测试结果。前端 611 项通过，lint 和 build 通过。安装、Nginx、见证、管理服务、Linux 暂存、回环 mTLS 与节点路由通过。临时 Compose 运行本次构建，配置回滚、函数日志及采集器故障隔离均通过。
- PostgreSQL 17.6.1.136 和 17.6.1.156 两组镜像的数据库备份、本机恢复点与独立恢复通过。另在 .136 验证 WAL 盘满及 Storage 适配器。Docker Desktop 绑定目录不支持所需扩展属性，Storage 使用 Linux tmpfs 和 JSON 扩展属性桥接，宿主文件系统原生行为仍需单独验证。
- 三成员 etcd、Patroni、PostgreSQL 的独立换证测试通过。临时集群完成计划切换、原主异常退出、写入口故障和仲裁丢失。原主退出至首次写入和身份验证成功耗时 46.404 秒。丢失多数后 13.189 秒观察到降级，5 条写入路径全部拒写。降级备库保留未同步逻辑槽时，实验按预设流程以新卷重建备库。该结果不证明原槽无损续订。
- 严格同步与异步选主、旧主隔离、pg_rewind 修复与交接、重新加入、替代席和重连对照通过。单例守卫验证 SQL、S3 旧连接断开与重连拒绝，继任者重复抑制通过。三席应用按 3、1、2 个副本分别完成两轮 HTTP 核对。Auth、Storage、Supavisor、网关排空、滚动更新和旧版角色迁移回退通过。
- 地域交付脚本 113 项通过。跨节点密码轮换、共享池维护、云端隔离及迁移只按本地用例覆盖范围记录，不将模拟的 SSH、云 API 或命令执行计入实机验收。

## 首轮失败与修复

1. Realtime TLS 用例的模拟服务器发完响应即关闭，偶发 TCP 重置。改为等待客户端结束，连续 5 次定向测试及完整工作负载套件通过。另启用 Docker 跑完单例套件。
2. Supavisor 初次建租户时，迁移进程能短暂响应 HTTP，两个会话场景在连接 5432 时失败。测试脚本现在等迁移和租户初始化成功退出，随后仍需通过 HTTP 健康检查和两个端口的实际 SQL 检查。新增离线用例验证初始化未完成时不会放行。副本离线套件 12 项通过。

## 会话验收结论

普通单活交接、新租户主库故障和已有租户迁移后主库故障均通过。已有租户迁移保留身份，重复应用无变更。详见[本轮容器报告摘录](2026-12-15-local-results.json)。

切主时两个端口已经绑定旧主的事务均中断。新租户实验中 Realtime 进程退出，由实验脚本重新启动同一容器。订阅恢复后通过原用户 JWT 和 PostgREST 补读断连期间的记录。三席核对了 5 条预期记录，并验证其他用户不可见。应用仍需处理连接重建、未确认事务核对和订阅补读。本项仅证明恢复流程有效，常驻控制器的跨主机自动接管留给实机验收。
