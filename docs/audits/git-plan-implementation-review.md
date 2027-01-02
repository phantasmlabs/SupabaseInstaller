# SupabaseInstaller 规划与实现审计

## 版本边界

通过 git ls-remote --symref 核实 GitHub 默认分支为 master（3d0627b8），main 为 ef5f3de5。未查到同名远端 bgsgs/analytics-040 分支。本文把本地 74b91aab 单列。它从 90d110a6 分出，后续两个提交只调整共享数据库迁移选择及说明。工作区审计开始时有 110 条修改、58 条删除、27 条未跟踪记录，均不计入提交成果。

依据为 Git 中的 PRD、12 月 12 日双模式路线、15 日登录及共享 Studio 计划、17 日 V3 规划与对应代码。GitHub Issues 查询无权访问，未覆盖在线工单。main 工作树中 12 月 25 日架构收敛草案未跟踪，且引用了后来被移除的模块，未作为已发布承诺。

## PRD 对照

以下代码路径按表中版本读取。已实现表示存在可调用的实现，未逐项进行生产验收。

| 范围 | 结论 | 证据与限制 |
|---|---|---|
| 阶段 1 安装核心 | master 与 main 已有 | scripts/install-supabase-manager.sh、apps/manager/internal/httpapi/projects.go、apps/provisioner/internal/compose。登录、项目创建、启停、删除、健康检查和 Docker 运行管理已有入口 |
| 阶段 2 服务管理 | 有配置与运行管理，完整验收待补 | main 的 httpapi/configuration.go 处理分区修改、TLS 和运行时同步。未逐项验证所有服务组合及网关切换 |
| 阶段 3 Auth | main 已有主要功能 | httpapi/projects.go 提供用户、邀请及 OAuth 应用接口，configuration.go 提供 OAuth、CAPTCHA 测试、密钥迁移及轮换。未证明所有第三方渠道真实授权成功 |
| 四渠道登录 | 开发实现已交付 | main 的 internal/social/providers.go、internal/socialedge 和 SocialProviders.tsx 覆盖微信、微博、支付宝、淘宝。计划记录原验收 8/15，补充开发 2/2，公网回调待验 |
| 阶段 4 Storage | main 已有配置 | apps/web/src/features/project/configuration/StorageSection.tsx 支持本地、通用 S3、AWS S3、R2 和兼容 API。切换后端不会迁移旧文件 |
| 阶段 4 Functions | 已有 | master 有部署、列表、回滚、删除。main 的 httpapi/functions.go 增加日志读取、清理，前端有 FunctionSecretsPage 与 FunctionsSection |
| 阶段 5 运维 | 部分实现 | main 有日志、运行时同步、备份及恢复。全量配置导入导出、完整指标和跨版本回滚未取得充分验收证据 |
| 共享 Studio | 未确认落地 | 12 月 15 日清单标记待实施，main 的 apps 和 internal 未找到共享 Studio 对应实现。缺少双项目隔离和迁移验收 |

## 双模式路线与 V3 计划

两份文件的 P 编号含义不同。main 在 ef5f3de5 移除了 K3s 和原生 HA 管理。以该提交的 docs/operations/install.md 和 httpapi/router.go 为准。旧路线图仍保留本机验证记录，不能据此向 main 用户开放集群功能。

| 双模式阶段 | main 可交付范围 | 本地 040 或历史证据 |
|---|---|---|
| P0 单机兼容 | 默认单机可用 | 存量环境升级仍要按版本回归 |
| P1 节点 | nodes.go 可登记远端 Docker 主机、管理独立项目 | cluster 参数不提供自动接管 |
| P2 恢复 | backups.go、recovery.go、dbbackup 覆盖备份、恢复副本和隔离恢复。定时备份、已完成 WAL 段、维护窗口恢复点需配置 | 跨故障域全实例恢复、持续写入和对象一致性仍需实测 |
| P3 主备与写入口 | 已移除原生管理 | 040 有 ha_create.go、ha_switch.go 和选主测试。需测旧主隔离、重入及客户端重连 |
| P4 自动接管 | 已移除 | 040 有 starter_controller 和 v3_failover 测试。需验证控制面离线、物理断电和分区 |
| P5 多副本 | 已移除集群管理 | 040 有 ha_scale.go、应用与读池测试。降级容量和持续峰值待验 |
| P6 迁移与区域恢复 | 仅保留独立项目恢复路径 | 040 有 ha_recoveries.go、迁移和演进演练。缺现场切流及地域 RPO/RTO |

V3 的 P0 分离调度、连接池和指标，P1 同步选主，P2 弹性读副本，P3 主库迁移，P4 在线演进均在 040 有代码或演练。P1 采用现有 K3s 控制器，未认定已部署 CloudNativePG。P5 只有局部测试证据。docs/supabase-v3.md 记录商城短测 3,120 次请求、624 笔新增订单，每档仅 0.32–1.23 秒。历史数据不能推算生产容量。040 的 scripts/k3s/system_database.py 选择 shared-040.psql，发布前还需更新仍引用 036 的 docs/operations/bgsgs-readiness.md 并核对真实制品。

## 本次复验

main 工作树执行以下命令，五包均通过。未复跑 master 测试。

```sh
go test -count=1 ./apps/manager/internal/httpapi ./apps/provisioner/internal/dbbackup ./internal/social ./internal/socialedge ./apps/manager/internal/configuration
```

从 git archive 74b91aab 解出的干净快照执行以下命令。101 项中 100 通过，test_v3_pool.Pool.test_docker_reuse 仅限本地 Docker，跳过。草案中的 test_project_services、test_project_lifecycle 在此版本缺失，不计入通过项。

```sh
cd scripts/k3s
python3 -B -m unittest test_project_starter test_starter_controller test_v3_recovery test_v3_backup test_project_scaling test_standard_gateway test_worker_bundle test_v3_pool test_v3_reads test_v3_move test_v3_evolve test_v3_metrics test_v3_failover test_v3_apps test_v3_expand test_v3_realtime
```

## 优先处理

1. 在默认分支 README 标明各分支支持范围，在 main 的历史 HA 文档顶部标注退役提交，避免按旧清单部署。
2. 若发布 main，优先验证旧单机升级、远端备份恢复、第三方真实登录。若继续 040，另行验证迁移版本、独立主机隔离、持续负载和异地恢复。
3. 共享 Studio 先完成双项目隔离基线。配置导入导出和指标按 PRD 补入口及验收证据。
