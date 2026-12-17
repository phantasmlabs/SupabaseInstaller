# Supabase 双部署模式与高可用容灾 Implementation Plan

> **历史计划** · 后续实施请使用 [2026-12-12 双模式实施路线图](2026-12-12-supabase-deployment-modes-ha-dr-roadmap.md)。新版按 P0–P6 交付，节点接入、异机恢复和多副本容量验收均有独立阶段。下文保留供追溯。

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans for each approved phase. This document is the program roadmap; first expand the selected phase into its own code-level implementation plan. Checkboxes track delivery gates, not work already completed.

**Goal:** 保留当前单机完整部署，并分阶段交付受管 Supabase 实例的备份恢复、跨节点主备与自动故障切换。

**Architecture:** 部署模式与服务预设、保护策略分开建模。单机沿用现有 Compose 执行路径；HA 增加节点路由、独立恢复流程和基于 Patroni/DCS 的数据库主备适配器，首版应用单活。Manager 编排和观察，HA 组件与节点 Agent 自主完成自动切换。

**Tech Stack:** 现有 Go / SQLite / React / Docker Compose / Nginx；新增 pgBackRest、Supabase 兼容 PostgreSQL HA 镜像、Patroni、etcd、S3 兼容备份仓库与高可用业务对象存储。

日期：2026-09-08。状态：已形成交付规划，尚未开始功能实现。

依据：[双模式设计](../specs/2026-09-08-supabase-deployment-modes-ha-dr-design.md)。以下文件标注“新增”时表示规划路径；migration 序号在各阶段执行时按仓库最新版本分配。

## 1. 发布形态与顺序

| 阶段 | 交付物 | 依赖 | 完成标准 |
| --- | --- | --- | --- |
| P0 | 部署模式模型与单机兼容基线 | 无 | 老数据/老请求继续完整单机部署 |
| P1 | 单机备份、数据库 PITR、隔离恢复 | P0 | 能在隔离目标恢复完整协调恢复点 |
| P2 | 多节点接入与异机恢复 | P0；恢复联调依赖 P1 | 原宿主机不可用时仍能在新节点恢复 |
| P3 | HA 镜像验证、主备部署、计划切换 | P1 + P2 | 同一实例跨节点主备，切换与重新加入通过 |
| P4 | 自动切换、入口联动与防脑裂 | P3 | Manager 离线时通过节点故障/网络分区演练 |
| P5 | 存量迁移、产品化及区域容灾验收 | P4 | 双模式可交付，迁移与完整恢复有实测报告 |

P1 的备份执行器与 P2 的节点连接可以并行；多节点路由和共享模型变更按明确模块所有权合并。P3 可提前做独立兼容性实验，但未完成 P1/P2 验收时不交付 HA 功能。每阶段一个设计补充、一个可执行子计划、若干小 PR；不把全部阶段合并成一个大 PR。

单机备份可在 P1 单独发布；多节点单机部署可在 P2 单独发布；P3/P4 为受控实验功能；P5 通过后公开 HA 创建入口。

## 2. P0：保留单机，建立部署模式边界

**主要文件**

- 新增 internal/contracts/deployment.go：部署模式与独立部署配置契约。
- 新增 apps/manager/internal/store/deployments.go：部署记录；新增 migration 回填旧实例。
- 修改 internal/contracts/project.go、apps/manager/internal/project/service.go、apps/manager/internal/store/projects.go、apps/manager/internal/httpapi/projects.go：创建/读取兼容。
- 修改 apps/web/src/features/projects/projectSchema.ts、apps/web/src/features/projects/NewProjectPage.tsx：默认单机，HA 未开放时不出现可提交选项。
- 新增 internal/contracts/deployment_test.go 与对应 store/API migration 测试；复用现有项目和 renderer 测试。

- [ ] 固定行为矩阵：standalone/ha × 现有四个服务预设 × 保护策略；FULL 仍表示完整服务集合。
- [ ] 用旧数据库 fixture 验证新增 migration 保留项目身份、端口、密钥和配置代次；建立默认本机部署映射。
- [ ] 创建请求未提供 mode 时为 standalone；未知 mode 拒绝；旧配置 PATCH 不得把 HA 降回 standalone。
- [ ] 引入部署策略选择边界，默认委托现有单机执行器。保持未启用新增保护策略的单机 renderer golden、默认安装命令和 Compose 安全边界；启用 PITR 所需的归档配置采用独立用例验证。
- [ ] 定义 ha 功能开关及 API 拒绝规则；UI 隐藏之外，后端也禁止未开放模式。
- [ ] 输出单机兼容报告和后续阶段的契约子计划。

**验收**：旧项目升级不重建容器、不改变凭据；新建 FULL 单机、配置更新、Functions、生命周期仍通过既有验证。普通拓扑字段写入不触发任何物理迁移。

## 3. P1：先让单机具备可验证的容灾能力

**主要文件**

- 新增 internal/contracts/backup.go、apps/manager/internal/backup/service.go、apps/manager/internal/store/backups.go、apps/manager/internal/httpapi/backups.go。
- 新增 apps/provisioner/internal/backup/manifest.go、executor.go、repository.go、restore.go、storage_checkpoint.go：分别处理清单、pgBackRest 调用、仓库、独立恢复和对象协调。
- 修改 apps/provisioner/internal/server/server.go、apps/manager/internal/operation/service.go、apps/manager/internal/store/operations.go：类型化接口与可恢复操作。
- 修改 apps/provisioner/internal/runtime/reconcile.go、apps/provisioner/internal/projectfs/root.go：显式初始化模式及恢复路径保护。
- 新增 apps/web/src/features/project/BackupsPage.tsx、RestoreProjectDialog.tsx；替换 apps/web/src/app/router.tsx 的备份占位。
- 新增 tests/integration/backup_restore_test.go、scripts/run-dr-acceptance.sh、docs/operations/backup-restore.md。

- [ ] 为备份、归档检查和恢复定义持久化操作：请求摘要、目标、执行归属、阶段、幂等标识与观察结果。重启后先查结果，不能因未知响应重复清空目标。
- [ ] 集成固定版本 pgBackRest 与兼容数据库镜像，使用直接数据库连接；验证完整集群备份、WAL 连续性、保留期和仓库认证。
- [ ] 对完整恢复点实现配置变更锁、Storage 写暂停/排空、数据库恢复边界、对象快照和内容清单；显示维护窗口影响。
- [ ] 实现加密恢复包，包含设计文档规定的密钥、db-config、配置、模板、镜像清单、Functions 和 TLS；支持独立恢复口令，避免源机器丢失后无法解密。
- [ ] 全部必需资产校验完成后才发布可恢复清单。数据库 PITR 和整实例协调恢复点分别建模、展示和校验。
- [ ] 建立 restore/adopt 执行入口。恢复不能调用现有 fresh install / Retry；非空目标、密钥缺失、WAL 缺段、版本不兼容在写入目标前拒绝。
- [ ] 首先在隔离目标完成恢复：使用 restore_id 独立 Compose project/标签、卷、网络、端口与代理文件，或独立 Docker daemon/VM。保留逻辑身份不等于复用生产运行资源；测试恢复/清理命令不能匹配生产 Compose 项目。
- [ ] 演练使用独立对象副本，不发布生产 Nginx 站点，不发送邮件/webhook、不执行生产定时任务、不写生产 S3。
- [ ] 实现恢复激活的旧实例隔离检查，以及无原 Manager 元数据时的离线包导入能力。
- [ ] 增加备份失败、归档积压、磁盘不足、最近可恢复时间告警；备份仓库在原物理节点之外。

**验收**：恢复 Auth 用户和原 token/签名身份、数据库 CRUD/RLS、对象字节、Functions code/secrets、Realtime 和连接池；破坏一个必需对象/WAL 段或提供错误口令时拒绝激活；恢复代码绝不进入 PGDATA/db-config 清理分支。单机不启用保护策略时继续原有行为。

## 4. P2：多节点接入与真正的异机恢复

**主要文件**

- 新增 internal/contracts/node.go、apps/manager/internal/node/service.go、apps/manager/internal/store/nodes.go、apps/manager/internal/provisioner/resolver.go。
- 新增 apps/provisioner/internal/node/identity.go、apps/manager/internal/httpapi/nodes.go、scripts/install-supabase-node.sh、deploy/docker-compose.node.yml。
- 修改 apps/manager/cmd/manager/main.go、apps/manager/internal/provisioner/client.go、apps/manager/internal/config/config.go：默认本机适配与按节点连接解析。
- 修改 apps/manager/internal/ports/allocator.go、apps/manager/internal/store/ports.go、apps/manager/internal/store/configuration.go 及新增 migration：节点作用域分配与待提交预留。
- 修改 Manager 的 lifecycle/configuration/functions/authadmin/httpapi 服务，以及 Provisioner/原生 Nginx Agent 的身份路由边界。
- 新增 apps/web/src/features/nodes/NodesPage.tsx、tests/integration/node_routing_test.go、tests/integration/remote_restore_test.go、docs/operations/nodes.md。

- [ ] 实现默认本机节点与远端节点注册、受信身份绑定、私网 mTLS、凭据轮换和能力探测；拒绝冒用 node_id。
- [ ] API 端口分配和候选配置预留全部以 node_id 为作用域；可用性以目标节点探测为准，不能因 Manager 本机占用相同端口而误拒绝。
- [ ] 逐条路由 create/configure/start/stop/delete、Functions 发布/日志、健康、资源、TLS 和 Auth Admin 请求；移除远程场景对 host.docker.internal 的依赖。
- [ ] 远端 Agent 继续独占本节点 Docker Socket，接受允许列表操作；管理端不使用远程 Docker Socket 或任意 shell。
- [ ] 单节点离线标记 UNKNOWN/离线并拒绝其不安全操作；其他节点继续管理。给每节点记录配置和制品观察代次。
- [ ] 将 P1 恢复工作流绑定新节点，重建所需镜像、TLS、外部数据库密钥和 Functions 采集器依赖。
- [ ] 关闭并隔离源宿主机，用另一台节点从备份恢复相同实例身份；验证演练与激活的不同权限和路由。

**验收**：两台节点可使用相同端口，同节点冲突及中断释放正确；路由操作不会误伤其他节点同名目录/容器；新节点恢复不读取原节点文件、镜像或证书。节点注册功能不要求已有单机用户修改安装方式。

## 5. P3：HA 兼容实验与可控主备

**主要文件**

- 新增 internal/contracts/ha.go、apps/manager/internal/cluster/service.go、apps/manager/internal/store/clusters.go。
- 新增 apps/provisioner/internal/ha/database.go、patroni.go、bootstrap.go、application.go：数据库角色、集群接口、克隆和应用单活职责。
- 新增 apps/provisioner/internal/render/ha.go、deploy/ha/Dockerfile.postgres、deploy/ha/docker-compose.node.yml、deploy/ha/patroni.yml.tmpl、deploy/ha/etcd.yml.tmpl。
- 修改 apps/provisioner/internal/render/services.go、environment.go、apps/provisioner/internal/runtime/backend.go、apps/provisioner/internal/compose/runner.go：通过模式选择适配器，不改变 standalone 输出。
- 新增 tests/integration/ha_bootstrap_test.go、ha_switchover_test.go、scripts/run-ha-acceptance.sh、docs/operations/ha.md。

- [ ] 先在独立 Linux 实验节点验证 Supabase 镜像与 Patroni 的进程管理、角色/扩展初始化、外部密钥、备份归档和复制槽兼容性，记录精确镜像 digest。
- [ ] 验证 A/B 数据节点与 A/B/C 三成员 DCS 的初始化和恢复；项目分别使用独立数据库集群 scope。实验失败时 HA 开关保持关闭。
- [ ] 备库由已建立数据库的物理备份/复制克隆，不走普通项目安装；共享逻辑身份和密钥，但使用独立数据磁盘。
- [ ] 引入私网 writer endpoint；所有依赖数据库的应用及管理 SQL 操作正确寻址。HA 的普通 Compose lifecycle 不自行启动独立主库或重置角色密码。
- [ ] 分发精确配置、Functions release、TLS 和镜像，标记每成员就绪代次。B 上生产应用写入/后台任务保持关闭。
- [ ] 集成计划切换：检查并调用一次集群接口，超时后观察主库；禁止猜测失败后反向 promote。
- [ ] 验证旧主 rewind/reclone 再加入，恢复后保持备库；验证 db-config/密钥一致且旧 token 保持有效。
- [ ] 验证 Realtime 复制槽接续/重建的实际行为、连接池刷新、WebSocket 重连；记录消息恢复语义，不把复制槽存在等同于业务验证。

**验收**：计划切换和旧主重新加入均成功，任意时刻最多一个可写主库；主备服务身份与制品相同；单机 golden 不变化；同一测试实例可从 HA 产生备份并完成异机隔离恢复。自动故障切换尚不对一般用户开放。

## 6. P4：自动切换、入口与分区容错

**主要文件**

- 新增 apps/provisioner/internal/ha/controller.go、readiness.go、fencing.go、ingress.go：节点本地角色观察、业务就绪、隔离机制和入口状态。
- 新增 deploy/ha/haproxy.cfg.tmpl：供既有冗余负载均衡器使用的 HTTP/TCP 配置；不新增单点入口。
- 修改 apps/nginxproxy/internal/site/site.go、apps/provisioner/internal/ha/application.go、apps/manager/internal/cluster/service.go：节点级入口与观察状态。
- 新增 tests/integration/ha_partition_test.go、ha_failover_test.go、ha_maintenance_test.go、docs/operations/ha-failure-drills.md。

- [ ] 集成经过实验验证的 watchdog/断电隔离机制，验证失去主库资格后不能继续写；无可靠隔离时拒绝开放自动切换。
- [ ] 本地控制器观察 Patroni 的权威角色并驱动应用启用、writer 路由和就绪；Manager 不另起数据库选主循环。
- [ ] 失去活动资格时撤销入口就绪、停止旧应用/后台任务并关闭连接池；不能确认停止时以整节点隔离阻止其重连新主库或直接写 S3。新端应用只能在旧端写入能力被撤销后激活。
- [ ] 外部冗余入口只接纳角色、配置、密钥、Functions 和业务探针均满足要求的成员；验证 API/WebSocket、session/transaction pool 和可选直连入口。
- [ ] 定义节点制品落后、备库复制延迟超阈值、DCS 无多数、磁盘满和归档异常的具体阻断/降级行为。
- [ ] 为 HA stop/维护/删除建立集群工作流；计划维护不会触发非预期拉起，删除不会遗留另一个可写成员。
- [ ] 在 Manager 完全停止时执行主节点断电、节点网络分区、DCS 多数丢失、入口故障、旧主返回和备库落后演练。
- [ ] 持续业务探针记录请求失败窗口、已确认事务丢失、主库数量、对象访问、Functions 和 Realtime 恢复结果。

**验收**：在满足候选资格和隔离条件的实验中，自动恢复目标 RTO ≤ 5 分钟；不满足条件时明确停止不安全接管。RPO 据实际写入和复制模式报告。实验结果包含 Manager 停机及源节点返回过程，不能只以容器变 healthy 判定通过。

## 7. P5：存量迁移、界面与正式发布

**主要文件**

- 新增 apps/manager/internal/deploymentmigration/service.go、apps/provisioner/internal/backup/storage_migration.go。
- 新增 apps/web/src/features/projects/DeploymentModeStep.tsx、apps/web/src/features/project/HighAvailabilityPage.tsx、DeploymentMigrationDialog.tsx。
- 修改 apps/web/src/features/projects/NewProjectPage.tsx、apps/web/src/features/project/ProjectLayout.tsx、LifecycleActions.tsx、OverviewPage.tsx、apps/web/src/app/router.tsx。
- 新增 tests/integration/deployment_migration_test.go、region_restore_test.go、docs/operations/standalone-to-ha.md、docs/operations/regional-recovery.md；更新 README.md 中已交付能力。

- [ ] 提供显式 standalone → ha 操作：前置恢复演练、节点准备、对象迁移、数据库克隆、生命周期交接、计划切换与最终验证。
- [ ] 本地 Storage → S3 实现可续传预复制、停写排空、增量校验、切换与源副本保留；存在新写入后回退必须同步差异。
- [ ] 提供 HA → standalone 的导出/恢复或停写交接流程；转换失败保留明确的权威主库，不通过改字段强行降级。
- [ ] UI 保持单机默认，HA 单独选择节点/保护策略；服务预设继续独立。展示复制角色、故障域、备库是否可接管、恢复点完整性、PITR 范围和最近演练。
- [ ] 配置、Functions、密钥轮换及受支持升级覆盖两种模式；数据库大版本升级不作为普通滚动重启或 HA 回退处理。
- [ ] 完成区域容灾演练：源 A/B/C、原 Manager 和源入口均不可用，在另一地域使用离线恢复包及异地仓库恢复。
- [ ] 在代表性生产规模数据上测量 RTO/RPO，并验证备份保留、WAL 积压、证书/凭据轮换及容量告警。
- [ ] 双模式完整回归、运维手册和故障矩阵报告通过后开放 HA 创建入口。

**验收**：老单机升级后行为一致；新单机 FULL 和新 HA 均可创建并完成业务验证；迁移保留项目 URL/身份/数据；两种模式的备份均能在源宿主机丢失后恢复。第一版区域容灾为受控恢复，不宣传跨地域自动双活。

## 8. 验证命令与执行环境

当前规划仅修改文档；下面是功能实现阶段必须采用的验证入口，不代表本次已运行。

从仓库根目录运行基础检查：

    go test ./internal/contracts/... ./apps/manager/... ./apps/provisioner/... ./apps/nginxproxy/...
    go test ./tests/integration/...
    npm run test --workspace apps/web -- --run
    npm run lint
    npm run build
    bash scripts/test-install-supabase-manager.sh
    bash scripts/test-install-nginx-proxy-agent.sh

预期：命令退出码为 0，所改行为有对应测试证据。现有完整单机验收在隔离 Docker 环境执行：

    bash scripts/run-acceptance.sh

新增脚本在对应阶段创建，发布阶段不得把“文件尚不存在”视为可跳过：

    bash scripts/run-dr-acceptance.sh
    bash scripts/run-ha-acceptance.sh

DR 脚本验证隔离恢复、损坏备份拒绝与源节点不可用。HA 脚本读取显式测试节点清单，确认独立实验资源后执行故障注入，输出结构化结果和 RTO/RPO 报告。物理节点断电、分区和硬件隔离验收需要至少 A/B/C 三台独立 Linux VM/机器及独立入口/对象仓库；同一 Docker Desktop 上多个容器只能做功能联调。

每个子计划在实施前补齐具体测试代码、最小实现变更、运行命令和预期结果。测试围绕真实故障边界编写，不为文案和可逆 UI 调整机械增加测试。

## 9. 启动顺序和退出条件

第一批实施 P0，以及 P1 的恢复资产清单与独立恢复路径。P2 的节点接入由另一个模块所有者并行推进，双方通过部署 ID/节点 ID 契约协作。优先交付可实测的异机恢复能力，再投入自动 HA。

任一阶段出现会改变单机默认行为、恢复清除已有数据、密钥身份不连续、不能证明单主或需要依赖源机器恢复的问题，停止该阶段的发布并保留已交付单机能力。数据库 HA 兼容性实验失败不会阻断单机备份/容灾交付。

下一轮实现以 P0 子计划为起点。本总计划不自动授权部署到生产环境，也不执行任何真实故障注入。
