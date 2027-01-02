# Supabase Installer 双模式实施路线图

2026-12-13 更新 · P0–P6 本机验证 · [结果汇总](../specs/2026-12-13-local-ha-validation.md) · [独立主机验收清单](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-host-acceptance.md) · [架构与兼容约定](../specs/2026-12-12-supabase-deployment-modes-ha-dr-design.md) · [P0 验收记录](../specs/2026-12-12-deployment-modes-p0-validation.md) · [历史路线图](2026-09-08-supabase-deployment-modes-ha-dr-roadmap.md)

**交付目标是让同一 Manager 管理单机和高可用集群，同时保持已有单机用户的安装、升级和管理体验。** 首批工作只建立部署模型与兼容性测试。集群创建和存量迁移要在故障演练及业务压测通过后开放。

本版采用 P0–P6。与 9 月草案相比，P1 先接入节点，P2 交付备份与异机恢复，P3 使用一主两备，P5 单独验证应用多副本和高并发，P6 完成迁移和发布。P0 已接入单机部署模型。官方 v0.8.6 与本地 v0.8.0 的 Docker 必测项均已通过，三组单机容量基线已归档。P1 已交付节点接入、按主机隔离端口和远端单机管理预览。见[接入手册](../../operations/managed-nodes.md)、[节点身份验证](../specs/2026-12-13-node-enrollment-validation.md)和[远端项目验证](../specs/2026-12-13-node-runtime-validation.md)。P2 已开放可选的[本机数据库备份](../../operations/database-backups.md)及[已完成 WAL 段归档与按目标演练](../../operations/wal-recovery.md)。[基础备份](../specs/2026-12-13-database-backup-validation.md)、[回放记录](../specs/2026-12-13-wal-recovery-validation.md)和[物理槽保留验证](../specs/2026-12-13-wal-retention-validation.md)列出了已测镜像和限制。支持在维护窗口采集[本机恢复点](../../operations/local-recovery-points.md)，已完成[离线对象与函数核验](../specs/2026-12-13-local-recovery-point-validation.md)及[Storage 表锁与 JWT 身份核验](../specs/2026-12-13-storage-coordination-validation.md)。新增[定时基础备份与保留审查](../../operations/backup-schedule.md)、[独立导出与可重启的恢复库](../../operations/isolated-recovery.md)。同机实验已覆盖[数据库接管](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-lab.md)、[应用副本与长连接](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/replica-lab.md)。集群模式支持[预检、临时预留、配置暂存、文件复核、持久分配与回滚](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md)。这一段记录前期交付状态。后续的私有创建、迁移和恢复入口见下表。

### 2026-12-15 按原计划复核

| 范围 | 已接入的功能入口 | 留待独立环境确认 |
| --- | --- | --- |
| P0、P1 | 默认单机、旧实例映射、按节点绑定的操作与凭据 | 旧机升级和故障节点隔离 |
| P2 | [节点仓库](../../operations/database-backups.md#远端节点仓库)、[连续同步与演练汇总](../../operations/isolated-recovery.md)、[排空](../../operations/capture-local-point.md)、[版本化对象](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-object-history.md)、[隔离应用](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-region.md#隔离启动应用) | 跨故障域归档、长时间写入和全实例异机恢复 |
| P3 | [三席联合换证](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-joint-reload.md)、[停服换证](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#停服更换整组证书)、[卷快照](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-seat-snapshot.md)、冗余写入口、[共享池维护](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-pool-maintenance.md)、[密码轮换](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-password-rotation.md) | 真实三席切换、证书链、旧主重入和各类客户端重连 |
| P4、P5 | 常驻控制器、见证与任期、冗余入口、[应用副本及任务](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md)、Functions 发布回滚与历史文件回收 | 主机断电、分区、降级容量和峰值流量 |
| P6 | [私有创建、双向迁移、异地恢复和交付](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-delivery.md) | 现场授权、五份验收记录、资源实测与地域 RTO/RPO |

下文保留原始通过条件和现场验证项。生产开放仍依赖独立主机记录和压测。专用运行环境的能力以各操作手册中列出的前提为准。

## 1. 交付顺序

[查看 26 项剩余工作、并行批次与验收依赖](2026-12-13-ha-parallel-delivery.md)。

| 阶段 | 主要交付 | 前置工作 | 允许开放的能力 |
| --- | --- | --- | --- |
| P0 | 部署模型与兼容基线 | 当前单机版本 | 旧命令、旧请求和现有单机实例保持原有行为 |
| P1 | 节点注册、身份认证、按节点路由 | P0 | 受控接入节点，原有单机继续运行 |
| P2 | 备份、PITR、隔离与异机恢复 | P0，异机验证依赖 P1 | 通过验证的单机备份和恢复可以独立发布 |
| P3 | 三个数据库节点、统一写入口、计划切换 | P1、P2 | 实验集群，应用可暂时单活 |
| P4 | 自动故障切换与旧主隔离 | P3 | 仅在验证过的故障环境启用自动接管 |
| P5 | 应用多副本、滚动发布与容量验收 | P4 | 按服务开放经过验证的多副本能力 |
| P6 | 双模式向导、存量迁移、地域容灾演练 | P0–P5 | 公开 HA Cluster 创建与迁移入口 |

P0 的 Ubuntu 实机升级验收仍待完成。P1 仅允许管理员将新单机项目放在显式开启项目管理的节点。后续需在独立 Ubuntu 主机上验证远端 Docker、Nginx、故障隔离和原生升级，并验证 P2 长时间高写入时的归档容量、完整恢复点和异机演练。提前做 PostgreSQL 镜像兼容实验和单机压测，尽早发现限制。单机每阶段均可单独交付。集群试验失败时保留已验收的单机路径，隐藏并在 API 拒绝未开放的能力。

## 2. P0 从兼容性开始

以下五项已接入单机路径。集群请求在创建与执行入口均被拒绝。真实 Ubuntu 升级、上游模板验收和业务压测的进度见下方清单。

| 顺序 | 变更范围 | 必须验证的行为 |
| --- | --- | --- |
| P0.1 固定基线 | [安装脚本测试](../../../scripts/test-install-supabase-manager.sh)、[创建 API 测试](../../../apps/manager/internal/httpapi/projects_test.go)、[渲染测试](../../../apps/provisioner/internal/render/render_test.go)、[创建向导测试](../../../apps/web/src/features/projects/NewProjectPage.test.tsx) | 记录旧命令、两种请求、服务选择、端口、卷、脱敏输出和生成的 Compose。覆盖四种预设、Envoy/Kong、`compact`/`upstream` 的适用组合 |
| P0.2 定义契约 | 在 [contracts](../../../internal/contracts/) 新增 `deployment.go`，扩展创建草稿和响应映射 | 使用 `deployment.mode`。只有创建时缺省为 `standalone`。未知模式、失效节点和未开放的 `ha` 均拒绝。旧版请求仍可提交 |
| P0.3 迁移元数据 | [store/migrations](../../../apps/manager/internal/store/migrations/)、[projects.go](../../../apps/manager/internal/store/projects.go)，新增部署存取方法 | 已加入迁移 017。老项目回填唯一的本机映射。重复启动不重复写入。项目、密钥和映射任一步失败均回滚 |
| P0.4 分离调度 | [部署检查](../../../apps/manager/internal/deployment/standalone.go)、[安装编排](../../../apps/manager/internal/install/orchestrator.go)、[配置编排](../../../apps/manager/internal/configuration/orchestrator.go)、[生命周期](../../../apps/manager/internal/lifecycle/service.go) | 单机目标校验通过后委托现有 Provisioner。拓扑缺失或未知时停止危险操作，禁止回退到错误主机。Manager 重启后已排队操作仍指向原目标 |
| P0.5 对齐入口 | [项目 API](../../../apps/manager/internal/httpapi/projects.go)、[前端 schema](../../../apps/web/src/features/projects/projectSchema.ts)、[请求组装](../../../apps/web/src/features/projects/NewProjectPage.tsx) | JSON 和带 TLS 文件的 multipart `draft` 执行同样的严格校验。无效方案不会暂存证书、占用端口或创建项目。未启用集群时维持旧向导 |

- [x] 从升级前的 SQLite 样本验证项目 ID、slug、域名、密钥密文、端口、配置和在途操作全部保留。通过安装脚本测试比对项目目录。普通配置仍由 `project_configuration` 保存。
- [ ] 重跑现有安装脚本升级 Manager、Provisioner 和原生 Nginx Agent，不触发已有 Server 重建、镜像刷新、密码轮换或项目文件迁移。默认单机不会新增常驻集群服务。
- [x] 保持创建、启停、重启的异步 `202` 契约和删除成功时的同步 `204` 契约。验证 `runtime` 删除保留数据，`data` 删除须精确匹配项目名。
- [x] 用[固定负载](../../../tests/capacity/workload.go)记录当前单机的实际服务版本、连接上限、请求延迟和资源占用，冻结可重放的测试数据和业务负载。对比基线不能通过替换预期样本来掩盖行为变化。

**P0 交付证据**包括升级前后对照、旧 API 测试、渲染差异和完整单机验收报告。如果已有实例被重建或身份改变，先修复并重新验证。

## 3. P1 让 Manager 识别多台机器

- [x] 扩展 [Manager 安装脚本](../../../scripts/install-supabase-manager.sh)，首次无参数沿用单机，`--mode cluster` 开启节点管理预览。升级省略参数保留已有模式。新增节点安装脚本和节点注册、撤销、证书轮换流程。
- [x] 为 Node 保存受信身份、私网地址、故障域、能力、心跳和凭据引用。只允许节点 Agent 使用本机 Docker Socket。验证过期、重复使用和冒用身份的加入请求均失败。
- [x] 在 [Provisioner client](../../../apps/manager/internal/provisioner/client.go) 前[解析目标](../../../apps/manager/internal/deployment/route.go)，校验项目、所属节点、拓扑代次及凭据代次。当前仅支持单成员、拓扑代次 1 的单机项目。覆盖配置、生命周期、健康探测、TLS、Auth Admin、Functions、日志和工作区清理。远程节点不能依赖 `host.docker.internal`。
- [x] 同步修改[端口分配](../../../apps/manager/internal/ports/allocator.go)、[已分配端口](../../../apps/manager/internal/store/ports.go)和[候选配置预留](../../../apps/manager/internal/store/configuration.go)。同端口可跨机器复用，同一机器的并发创建和配置更新保持互斥。
- [x] 节点状态查询设置独立超时和采样时间。保留 `GET /api/host/resources` 的本机语义，远端资源单独查询。验证一台断连时另一台的心跳、本机资源和项目列表仍可用。
- [ ] 独立 Ubuntu 节点断连时继续执行其他项目的配置更新、生命周期任务和 Functions 发布，复查错误目标与在途操作隔离。

[迁移 018](../../../apps/manager/internal/store/migrations/018_node_scoped_ports.sql) 和[并发用例](../../../apps/manager/internal/ports/node_allocator_test.go)已覆盖同节点竞争与跨节点复用。[迁移 019](../../../apps/manager/internal/store/migrations/019_managed_nodes.sql) 和[双节点测试](../../../apps/manager/internal/nodes/service_test.go)已接入真实双向 TLS、端口探测与代次校验。[迁移 020](../../../apps/manager/internal/store/migrations/020_operation_targets.sql) 在入队时保存目标。[远端项目测试](../../../apps/manager/internal/httpapi/remote_integration_test.go)覆盖跨节点同端口、旧任务与迟到响应被拒绝，以及一端断连后另一端继续变更配置和发布函数。Docker、Nginx 和业务服务使用测试替身。

**通过条件**是一个 Manager 同时管好本机和两个远端实验节点。旧项目所有操作仍落在本机，相同端口能跨节点独立使用，故障节点不会误用其他节点的文件或容器。

## 4. P2 先证明数据可恢复

[独立数据库恢复](../../operations/isolated-recovery.md)已支持将基础备份、指定时间或指定 LSN 的 WAL 回放结果保留在新卷。单机 PostgreSQL 17 验证断开导出仓库后可重启，异机恢复仍待验收。

- [x] [旧主停库诊断](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/internal/hapgprimary/rewind.go)只读核验修复条件，未自动修改旧主。

- [x] [备库首次克隆和重入](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/internal/hapgprimary/standby.go)按卷认领记录分离。

- [x] [独立恢复卷停库核验](../../operations/isolated-recovery.md#核对并停库)，新回执绑定配置摘要。

- [x] 本机项目可手动发起数据库备份。Backups 页展示最近 50 条任务、最近验证时间、镜像、版本、LSN 和密文摘要。Manager 持久化清单，已发布记录不可更新。
- [x] 用两版 PostgreSQL 17 镜像验证 `pg_basebackup`、`pg_verifybackup`、`db-config` 备份和加密归档。移除源容器和配置卷后，以独立密钥完成无网络启动及读写演练。
- [x] 隔离首次安装与现有数据库。仅清理当前安装独占且可验证的资源。未实现的初始化模式在创建资源前拒绝。
- [x] 支持按本机项目 ID 选择定时基础备份、失败与超期日志告警。离线审查每个修订的保留份数和时间窗口，保护所有恢复点与 WAL 依赖。只读审查不删除归档。
- [x] 独立导出加密基础备份、指定恢复点或完整的已提交 WAL 前缀。导出到新目录并核验副本，拒绝覆盖、密文损坏和缺段。独立密钥单独交接。
- [x] [挂载目录增量同步、演练历史和恢复点对象比较](../../operations/isolated-recovery.md)，已验证断开源实例后比较同项目两份本机恢复点。
- [x] 接入远端节点独立仓库、集中演练历史、面向独立挂载点的持续同步和在线对象完整性核对。已支持[按策略清理过期基础备份](../../operations/backup-schedule.md#逐份清理过期基础备份)。
- [x] 为已验证的本机基础备份按项目启用加密 WAL 段采集，重启后续传。Backups 页面显示最近检查、归档边界及缺段、滞后和失联状态。
- [x] 在两版镜像中从独立副本按时间或 LSN 回放到中间事务，记录临时库实际回放证据。验证缺段、段回收、篡改、采集中断和目标不可达时的行为。
- [x] 评估 pgBackRest 和物理复制槽，交付可选的源库 WAL 保留。只允许有限上限，已提交归档后才推进槽。验证仓库不可用、并发积压与追赶、槽失效、3 MiB 临时文件系统写满和重试。两版镜像在丢失源库后均恢复并核对 80,000 行。
- [ ] 验证独立故障域仓库的连续归档、长期高写入吞吐、过期清理、时间线变化和可承诺的恢复窗口。当前源库保留有上限，轮询只采集完整段。
- [x] 发布可选的本机恢复点。管理员暂停写入后采集数据库、本地对象、模板、运行配置和函数版本。用隔离数据库逐项核对对象，再以独立密钥离线提取，读取对象并调用当前和回滚版本的函数。
- [x] 为本机恢复点提供可选的 Storage 元数据写入协调。验证两表写阻塞、并发读取、其他表写入、取消、锁冲突及连接丢失。离线核对归档内的角色令牌、可选非对称密钥组及恢复库中的 JWT 设置。
- [x] 专用 systemd 单元和独立对象卷支持排空 Storage API、后台任务及直接文件写入。版本化 S3 支持覆盖和删除历史。恢复包可携带[未下发的密钥、TLS 和入口配置](../../operations/local-recovery-points.md#加密补充项目密钥tls-和入口配置)。
- [ ] 在真实文件系统和外部对象后端验证整实例资产与一致性边界后开放异机恢复。
- [x] 通过 `restore-point` 从本机恢复点发布独立的 PostgreSQL 数据卷及项目文件。`recovery-db` 在归档移走后可独立启停。两版镜像均验证错误密钥拒绝、重试不丢数据和重复操作保护。
- [x] 独立于首次安装的 [restore-point 与 restore-all](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-region.md) 使用新卷和独立目录。备库 [standby_clone 和 rejoin](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/internal/hapgprimary/standby.go) 按卷对和原有认领记录选择，禁止失败后退回首次安装。
- [ ] 在独立宿主机中断恢复与重入，复核重试、回滚均不会清空已有 PGDATA 或 `db-config`。
- [ ] 先恢复到隔离的 Compose 项目或独立虚拟机，再断开原节点和原 Manager 做异机恢复。测试同 slug 资源隔离，禁止演练环境向生产对象仓库、邮件和 Webhook 写入。

**通过条件**是从异机恢复 Auth 用户及旧令牌、RLS 权限、数据库读写、对象原始字节、函数与密钥、Realtime 和连接池。错误口令、缺失对象、WAL 缺段、版本不兼容或目标非空时不得激活。数据库 PITR 与完整实例恢复点分别出具证据。

## 5. P3 建立一主两备与稳定写入口

新建实验集群已接入[连续启动与断点恢复](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#连续启动实验数据库)，从已准备的 Server 到一主两备和私网写代理。本地已模拟备库响应丢失后继续启动，跨主机验收仍待执行。

- [x] Patroni 与 PostgreSQL 联合重载，独立跟随卷通过 TLS 复制验证。

- [x] 本地 etcd 单席证书切换与独立演练卷原子交接、失败回退。

- [x] Manager 分阶段调度 SQL 证书轮换，隔离重入验证覆盖从库重启后的 WAL 回放。

- [x] 实现单席证书重载 RPC，并在独立修复副本上验证真实流复制和只读跟随。

- [x] 三实例轮换支持断点恢复，旧主隔离副本通过实际修复与 SQL 核对。

- [x] 本地 PostgreSQL 重载证书并通过新连接复核，独立离线副本可采集为旧主预演快照。

- [x] 完成三席证书本地轮换与逆序恢复，以及分叉旧主只读 pg_rewind 预演。

- [x] [候选证书持久化与复核](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#准备轮换候选证书)已接入管理界面，运行时继续使用原代。

- [x] [三席双 CA 暂存与复核](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/apps/manager/internal/hapreflight/trust_overlap.go)已接入节点 mTLS RPC，需由调用方提供两套已安装的证书记录。

- [x] [节点双信任暂存](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/internal/hatruststore/rotation.go)支持两代安装复核和独立回执。

- [x] 同机隔离验证三成员 etcd、独立数据卷上的一主两备、两条 Envoy 写入口、GoTrue 真实注册和 PostgREST RLS、计划切换、物理槽和 PG17 逻辑事件。双备暂停时验证异步确认和严格同步等待。见[实测记录](../specs/2026-12-13-ha-lab-validation.md)。
- [x] [连接池与切主联动](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/replica-lab.md#主库硬停时的连接恢复)核对两个 Supavisor 在主库硬停前后的实际连接目标、两条长事务中止和重连，验证 Realtime 进程退出后由脚本重启、用户重新订阅和补查。只按物理槽计数备库，排除逻辑复制发送进程。
- [x] [已有测试租户](../../../tests/replicas/evidence/2026-12-13-tenant-failover.json)复现 v0.8.0 原模板更新后地址未变。实验池启动前核对身份并单独更新 `db_host`，重复操作未改动，切主后会话池和事务池均抵达新主。

- [ ] 在 A、B、C 三个独立故障域验证 Supabase PostgreSQL、Patroni、三成员 etcd 的组合，记录精确版本和镜像摘要。检查初始化角色、扩展、内部数据库、密钥、归档与复制槽。
- [x] Manager 与隔离实验共用[数据库配置渲染器](../../../internal/haconfig/render.go)。为每个预留方案分配独立 scope，输出三个节点的独立卷名、一次初始化或恢复、两份克隆、三成员 etcd 与 Envoy 主库探针。[严格同步联测](../../../tests/replicas/evidence/2026-12-13-rendered-failover.json)完成选主、重克隆、订阅补读和租户迁移。
- [x] [三节点配置引导实验](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-lab.md#从三台临时-agent-的暂存文件引导)使用临时 Manager 和三个 mTLS Agent，经原始预留和三份文件验真后在隔离引擎启动。已验证初始化中断、清空本轮临时资源后同一次暂存重试、九个独立卷、双入口严格同步写入、非同步备库原卷重启和补读。[结果](../../../tests/ha/evidence/staged/2026-12-13-replica-restart.json)限于全新实例。正式安装还需绑定 Server 生命周期和跨主机执行能力。
- [x] [持久资源分配](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#持久分配)保留同一个分配 ID 和独立 scope。[迁移 026](../../../apps/manager/internal/store/migrations/026_ha_allocations.sql)在同一事务中固定三节点端口与容量、保存配置、登记临时文件清理。支持重启后复核、下载、显式释放和重复请求。通过[清除暂存后重新引导](../../../tests/ha/evidence/staged/2026-12-13-allocated-bootstrap.json)。
- [x] [准备 Server 身份](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#准备-server-身份)。[迁移 027](../../../apps/manager/internal/store/migrations/027_ha_servers.sql)将持久分配、第一代启动清单和加密项目密钥绑定，保护 slug 和 HTTP 主机名。已覆盖重启恢复、错误主密钥拒绝、单机并发冲突、复核、退役和释放。[隔离实验](../../../tests/ha/evidence/staged/2026-12-13-allocated-server.json)由清单选取持久数据库配置，未下发项目密钥。
- [x] [单机模拟整席掉线](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-lab.md#单机模拟整席掉线)。在核对持久分配后，使用独立证书验证三成员 etcd 的双向 TLS、网关回连和 Patroni 的实际 v3 调用，拒绝无凭据、错误主机名与错误用途的客户端。CA 仅用于当次隔离网络。
- [x] 已准备的 Server 可通过 Manager [下发和清理 etcd 短期证书](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#下发-etcd-证书)。[迁移 028](../../../apps/manager/internal/store/migrations/028_ha_trusts.sql)记录三席进度，支持重启续清、重复复核、过期清理和退役互锁。已接入 Agent 的文件操作与管理界面，尚未绑定运行中的容器。
- [x] [准备节点工作目录](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#准备节点工作目录)。[迁移 029](../../../apps/manager/internal/store/migrations/029_ha_workspaces.sql)持久记录三席目录准备、复核和清理进度。已覆盖回执丢失、重启续清、非空目录保护和退役限制。[本机引导](../../../tests/ha/evidence/staged/2026-12-13-allocated-workspace.json)使用三席回读配置、临时卷和独立测试证书完成一主两备及双写入口检查。
- [x] 支持到期前自动准备候选，维护中停服换证与撤销。专用 Linux 运行时按三阶段逐席重载 etcd、SQL、Patroni 与客户端，再检查入口。Docker 的不可变证书挂载仍需停服替换。
- [ ] 在每席实测网络连通与 etcd v3 请求、复制和 Patroni REST 的重连、业务入口信任更新及旧证书拒绝。
- [x] [三成员 etcd 启停](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#启停三成员-etcd)已接入 Manager、Agent、前端和[迁移 030](../../../apps/manager/internal/store/migrations/030_ha_dcs.sql)。支持固定本地镜像、独立网络、只读证书挂载、线性一致读、重启续停和原数据重启。已在单个 Docker 引擎完成[回环联调](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/apps/manager/internal/httpapi/ha_dcs_integration_test.go)。
- [x] A 席 PostgreSQL 17 [离线初始化](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#离线初始化-postgresql-17)接入 Manager 和 Agent。[迁移 031](../../../apps/manager/internal/store/migrations/031_ha_seeds.sql)绑定工作目录和系统标识。[本地联调](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/apps/manager/internal/httpapi/ha_seed_integration_test.go)覆盖回执丢失和重启复核。
- [x] 三席独立签发 [PostgreSQL TLS 证书](../../../internal/hapki/postgres.go)，A 席[初始化](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/internal/hapgseed/seed.sh)强制 SQL 和物理复制协议校验服务端证书及系统标识。
- [x] [A 席 Patroni 接管](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#运行-a-席-patroni)已接入 Manager 和运行时 Agent。[迁移 032](../../../apps/manager/internal/store/migrations/032_ha_primaries.sql)记录运行代次并阻止提前停止 etcd。[隔离联调](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/apps/manager/internal/httpapi/ha_primary_integration_test.go)覆盖 Manager 重启、重复启动、原卷复核和再次接管。
- [x] [管理 B、C 备库](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#克隆和管理-bc-备库)。[迁移 033](../../../apps/manager/internal/store/migrations/033_ha_standbys.sql)保存各席运行状态并禁止提前停主库。三席经双向 TLS 转交根密钥，[物理克隆](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/internal/hapgprimary/clone.sh)验证主库身份，[本机联调](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/apps/manager/internal/httpapi/ha_standby_integration_test.go)覆盖原卷重启和两份备库回放。
- [x] 在 Manager 接入[计划切换和回切](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#计划切换和回切)。[迁移 034](../../../apps/manager/internal/store/migrations/034_ha_switches.sql)持久化切换状态和停机保护。[本地集成测试](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/apps/manager/internal/httpapi/ha_switch_integration_test.go)覆盖两席接管、旧主重新跟随、管理端重启和写端点复核。跨机验收单列 H1i。
- [x] 接入跨机私网、自动选主、旧主隔离和受限重新加入。停服后可备份非空工作目录和数据库卷对，隔离还原后按维护流程退役。应用运行代次独立于数据库。
- [ ] 联合验证跨机重入与退役，确认普通 Compose 重建不重置数据库角色。
- [x] [标准应用配置代次](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/apps/provisioner/internal/haapp/stage.go)独立于数据库 Compose。管理 SQL、角色初始同步和 Storage 计数可经 [ha-admin 客户端](../../../apps/provisioner/internal/compose/runner.go)指向可写入口，Functions 可选本席会话池。支持[离线生成与检查三席配置](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#本地检查应用配置)。
- [x] [集群 Supavisor 脚本](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/apps/provisioner/internal/hapooler/tenant.exs)支持并发初始化、地址核对、显式更新、重试和反向更新。[隔离测试](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/apps/provisioner/internal/hapooler/live_test.go)覆盖 PostgreSQL 17 和 Supavisor 2.9.5。单机沿用原有模板。
- [x] 支持 PostgREST 与 Functions 在三席配置不同数量的副本。按 3/1/2 创建容器并核对数量。HA 配置挂载独立的 [Supavisor 租户只读核对脚本](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/apps/provisioner/internal/hapooler/verify.exs)。
- [x] [单机隔离运行应用副本](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#运行应用副本实验)。支持按席位启停 PostgREST 和 Functions、核对配置代次和容器归属、逐副本 HTTP 健康检查、客户端轮询与单副本中断恢复。
- [x] [私网 HTTP 网关联调](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#验证私网-http-网关分流)。固定 Envoy 入口按 DNS 轮询，停止 REST 或暂停 Functions 后检查存活副本、空上游拒绝和恢复。业务网关及多机入口仍待接入。
- [x] [托管私网应用副本](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#托管私网应用副本)第一批接入 Manager、Agent、节点安装脚本与 Web。按席位启停 PostgREST 和仅含健康入口的 Edge 运行时，逐副本复核。[迁移 036](../../../apps/manager/internal/store/migrations/036_ha_apps.sql)保存运行身份并保护依赖代理。跨机验收单列 H1k。
- [x] [私网网关快照](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#下载托管应用的私网网关配置)接入 Manager 和 Web，按已运行席位生成 Envoy 配置。保留手动下载入口。
- [x] [托管私网 HTTP 网关](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#托管私网-http-网关)接入 Manager、Agent 和 Web。[迁移 037](../../../apps/manager/internal/store/migrations/037_ha_gateways.sql)绑定应用快照，网关停止确认前禁止增删应用。变更应用布局需先停后启。
- [x] [迁移 039](../../../apps/manager/internal/store/migrations/039_ha_gateway_seats.sql)支持按应用席独立托管多个私网 Envoy，保留旧网关身份，新增共享与独立 DNS、批量复核和逐席替换。跨主机故障验收、健康感知的外部入口、配置热更新及公网认证仍待实现。
- [x] [单文件及同目录多模块 Edge 运行时](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/internal/haapps/functions.go)支持按摘要暂存、只读加载和私网调用。仅用于受信代码的隔离实验。
- [x] [私网函数版本管理](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#私网函数版本管理)已接入 Web、Manager 和 Agent。[迁移 038](../../../apps/manager/internal/store/migrations/038_ha_functions.sql)保存加密版本并冻结运行中的选择。支持停机后选择历史版本、停用和重启发布。已支持多文件制品、按席发布与回退，停止最后一个 Functions 容器后核对挂载与内容再回收历史文件。
- [x] [迁移 040](../../../apps/manager/internal/store/migrations/040_ha_function_history.sql)允许删除未选中版本并回收 Manager 配额，保护选中版本。
- [x] [迁移 041](../../../apps/manager/internal/store/migrations/041_ha_app_jwt.sql)保存应用鉴权模式。新部署的私网函数校验项目 JWT，支持管理员确认后签发短时 anon 测试令牌。旧应用重启后升级。
- [x] [按席网关排空](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/internal/haappgateway/drain.go)关闭新连接，确认存量连接结束后再删除。中断后可重试，旧参数容器仍使用原清理方式。
- [x] [Supavisor 维护编排](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/apps/provisioner/internal/hapooler/maintenance.go)支持迁移及回执丢失后的恢复，[受控 TCP 入口](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/apps/provisioner/internal/hapooler/ingress.go)可观测副本连接，同进程多个入口支持联合隔离和恢复。跨机协调仍待接通。
- [x] [双 CA 信任窗口](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/internal/hapki/rotation.go)支持三席混合代次 TLS 握手测试，线上证书下发和重载另行实施。
- [x] 应用代次接入 Agent 启停和故障恢复，支持非对称布局和单席多副本。[共享池维护](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-pool-maintenance.md)支持单 Linux 宿主管理同一租户全部副本的入口隔离、排空、停池和复流。各席独立租户由 Agent 更新口令和 CA。
- [x] Manager 维护窗口支持[跨节点密码轮换](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-password-rotation.md)、[三席校验](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-password-seats.md)、中断续作和回退。
- [ ] 实机联调管理 SQL、两种池端口、三席复制及密码回退。
- [x] 在 Manager、Agent 和节点安装脚本中接入[私网双写入口](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#私网双写入口)。[迁移 035](../../../apps/manager/internal/store/migrations/035_ha_writers.sql)保存代理身份与停止保护。[代理运行时](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/internal/hawriter/runner.go)验证成员证书和主库健康，[SQL 复核](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/internal/hapgprimary/writer.go)确认实际连接目标。覆盖计划切换和代理独立启停，实机验收单列 H1j。
- [x] 接入[全部入口复核](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/apps/manager/internal/hapreflight/routes.go)，在首选入口移除后验证 libpq 通过后续入口提交并在两台备库回放。
- [x] 冗余写入口覆盖内部应用、管理 SQL、Supavisor 会话池和事务池。选配直连需预留连接预算并经过写代理。
- [ ] 验证计划切换超时后查询结果、旧连接断开重建和旧主作为备库重新加入。
- [ ] 分别验证异步与同步策略下的写延迟、确认写入损失和无合格备库时的行为。验证 PG17 逻辑复制槽及 Realtime 实际续订，保留完整恢复演练。

**通过条件**是 A、B、C 都实际保存数据库副本，依次验证备库接管和原主重入。每次切换只有一个写主，旧令牌和业务地址保持有效，所有连接路径均指向正确角色。

## 6. P4 在 Manager 离线时自动切换

按原范围，功能实现已转入 P5。下方六项联合与实机验收暂缓，保留未勾选状态。独立见证的信任配置和下一任期授权仍需人工确认。未据此开放生产自动接管，也未确认恢复时间目标。

[本地控制器](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/internal/hapgprimary/failover_controller.go)已接入双副本观测与 etcd 单任期竞争标记。隔离测试中同一任期只有一个申请成功。生产自动切主仍关闭。Manager 的计划维护状态在重启后继续阻止启动和切换，独立控制器使用的 etcd 维护标记仍需单独管理。

[本机接管入口](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/internal/hapgprimary/takeover_local.go) `LocalTakeoverPlan.Run` 在 A 健康时锁定三席身份。发现租约空缺后，先断开旧入口，再[停旧主并核对离线 WAL](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/internal/hapgprimary/fence_local.go)。通过两轮仲裁和一次性占位后，仅允许选定备库通过 [Patroni 钩子](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/internal/hapgprimary/promotion_local.go)竞争。确认新任期并在[独立卷重建只读热备](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/internal/hapgprimary/rejoin_local.go)后，才重新监听原地址。原卷保留，重建副本不参与选举。重建失败会延长停写时间。

[双入口](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/internal/hapgprimary/takeover_writers.go)可通过 `Alternate` 启用。两个地址共用连接上限和写许可，一个监听失效时另一个继续服务。切换时先排空两处连接，再按原地址整组绑定。启动和重新绑定任一地址失败时关闭整组。etcd 只读观测可在三个固定 TLS 成员之间切换，提升占位请求一旦发出便不自动重试。长任期可使用创建后从未修改的原租约作为历史起点，空缺期仍逐版本复核，历史不足时拒绝接管。

`JoinRestrictedSeat` 默认关闭。启用后，[旧席重入](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/internal/hapgprimary/rejoin_local_seat.go)会把新卷从独立热备交给受限 Patroni 副本，复核成员租约、复制来源、时间线与 WAL。重入失败时保持停写，原独立热备可能已停止。旧主原卷和停止的容器仍由隔离流程保留。

本机 PG17 容器分别验证停机隔离、TLS 复制和离线卷交接。[真实选举专项](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/internal/hapgprimary/promotion_local_live_test.go)使用三成员 mTLS etcd、HTTPS Patroni 和 PostgreSQL 证书校验。实验脚本负责停 A 和写入占位，原始提升脚本及钩子负责选定备库竞争，另一台保持只读。严格同步复测曾因同步席位记录不一致而在提升前中止。实验现等待 SQL 和 etcd 同步指派一致后再停主，并保留空位前的历史复核。最新严格同步和异步复测均只有 B 成主，C 保持只读。[写入口联合测试](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/internal/hapgprimary/takeover_local_test.go)使用模拟仲裁与提升、真实 TCP 会话。完整 Go 接管入口和重建后的真实三席注册仍待联调。

[常驻 Agent](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/internal/nodeapi/ha_writer_ingress.go)在任期变化或信任过期后持久撤销授权，重启后可待命，匹配的新授权到达后重新绑定。[短期授权](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/internal/hapgprimary/writer_grant.go)支持原子文件投递和[双向 TLS 发送](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/internal/hapgprimary/writer_grant_remote.go)。Agent 根据[本地预置配置](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#单任期签名接管)接收续签，持久绑定唯一后继。授权上限 10 秒，本地仲裁、证书、容器和 SQL 检查仍须通过。

[分布式控制器](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/internal/hapgprimary/takeover_distributed.go)通过独立 mTLS 端点并行绑定当前两席备库，采样两次。目标[备库服务](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/internal/hapgprimary/replica_remote.go)独立复核任期、同步席位、单次占位、隔离证明及本机 WAL。控制器不再要求挂载备库 Docker 套接字。既有 `RunRemote` 仍供两备库同机时使用。两席均须预配写端口和接收授权。节点安装脚本可通过 [`--ha-writer-grant-dir`](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#单任期签名接管)导入预置信任材料。

- [x] [常驻控制器和采样服务安装集成](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#分布式接管实验)。运行时 Agent 通过 `--ha-takeover-dir` 选择独立或同机部署，支持离线预检、启动重试、任期绑定及随 Agent 停止。隔离 Docker 已验证 Linux Agent 启停、端口重绑及不安全密钥权限拒绝。

- [x] [独立见证部署](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-witness.md)。独立 Linux 服务通过 mTLS 查询电源、卷隔离和最终 WAL，持久记录已签任期。安装器已在 Ubuntu 容器模拟 systemd 测试，实际设备与主机启动待验收。
- [x] [跨任期重新登记](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#跨任期重新登记)。支持 A、B、C 任一主库及其他两席备库，已接入新主确认、签名历史校验和旧授权拒绝。[隔离联测](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/internal/hapgprimary/failover_etcd_live_test.go)使用真实 etcd 和 mTLS 完成 A→B→C→A，数据库与设备读数为模拟。每次换主后须恢复两席备库，人工确认新主任期并更新见证与节点配置。未实现无人值守的连续换主。
- [x] [管理服务](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-management.md)和[专用 KVM/Btrfs 实验适配](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-device.md)接入独立见证，按任期核验主机、卷、持久隔离锁和离线 WAL。管理服务与见证已在隔离容器中通过实际 mTLS 联调，使用模拟设备。PostgreSQL 17 急停后核对 WAL 末端并拒绝异常尾部的测试独立通过。
- [x] 写入口自动保存本任期首份已验签授权。运维执行 `--ha-confirm-writer recovered` 后从持久记录生成下一份本机配置，检查三席状态、主库租约、两备库身份与回放进度。旧主恢复、设备隔离及后续任期重新登记仍需要可信外部流程。
- [ ] 实验宿主机真实隔离锁、KVM 和 Btrfs 权限与隔离核验，三机跨主机网络与完整接管验收。其他设备须按实际管理接口适配。

[旧席恢复候选资格](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/internal/hapgprimary/rejoin_local_election.go)需要同时启用 `JoinRestrictedSeat` 和 `RestoreCandidate`。`OnCandidate` 可在切换流程运行期间接收候选能力。下一轮 `RunReelection` 仍需独立的现任主库隔离证明、另一备库身份和单次占位。未放开 Patroni 的无条件提升。同机真实 Patroni 二次切换已验证异步 A → B → 新卷 A、严格同步 A → B → C。严格同步下重建的 A 成为 C 的同步备库。两种模式均核对了两笔提交，原 A 保持停止。严格同步曾有一轮已提升却未在 10 秒内确认集群状态，保留失败记录，原因未确定。复测未延长授权期限。实验脚本负责故障和占位，未覆盖整套常驻服务。

- [x] [实验集群整组停服与恢复](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#整组停服与恢复)。显式维护停服按运行代次记录，Manager 在回执丢失或重启后续作，完成前禁止解除维护。保留数据和分配。上游移流和独立控制器维护仍需单独执行。
- [x] [受控 SQL 切流](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#通过写入许可切流)。三席私网地址由安装器配置，代理只经写入口访问主库。隔离 Docker 使用真实 Envoy 和模拟写许可验证 B→停写→C 及旧连接撤销，跨主机网络与真实许可联测另验。
- [x] [专用 KVM 持久隔离程序](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-hold.md)。外部管理器显式授权，先写入隔离意图，再停止来宾与数据导出并封存只读卷。仅离线测试通过，未在宿主机执行。

- [x] 绑定容器与数据库进程采样副本，严格同步使用原主任期内的同步席位记录。

- [x] etcd mTLS 空位观测与受保护的单次提升流程，实际执行依赖可信适配。

- [x] 签名隔离证明与双次仲裁观测用于生成短期候选建议，未执行生产提升。

- [x] 安装器按需挂载独立写入口目录，节点身份保持只读。

- [x] 可写状态目录下持久化写入口撤销，阻止进程重启后恢复旧授权。

- [x] Agent 支持人工授权的任期热交接，先关闭旧监听及会话。

- [x] Agent 可选启动单任期写入口，证明失效时撤销会话。换主仍需人工确认。

- [x] [可撤销 TCP 写入口](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/internal/hapgprimary/ingress.go)已在隔离环境验证断连，生产默认关闭。

- [x] [持续写入准入控制](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/internal/hapgprimary/gate.go)支持超时、任期变化、隔离失效时撤销许可。生产入口接线另列。

- [x] [写主观测和准入判定](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/internal/hapgprimary/leadership.go)已实现。旧主隔离证据由外部提供，尚未接入自动切流。

- [x] 同机实验全程不依赖 Manager。验证主库进程退出后的选主、滞后备库排除、单写入口失效、旧主新卷重克隆、失去 etcd 多数时三个节点和两个写入地址均不可写，以及恢复后逐笔对账。
- [x] [同机断网复测](../specs/2026-12-13-ha-lab-validation.md)先确认旧主已停止，再观察新主可写。首轮未证明先后顺序，保留失败记录和复测参数。逻辑事件出现过重放，后续切换需逐一验证候选槽和消费端去重。

- [x] [同机复合故障](../../../tests/ha/evidence/dcs/2026-12-13-dcs-tls.json)验证单票掉线超过租约后仍可提交、整席停机后新主接管、独立新卷重克隆、失去多数时停写。六路客户端 54 笔确认写入和七笔阶段探针均通过恢复后对账。仅验证同一引擎内的控制行为。
- [x] [接管后副本准备与维护清理](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#接管后的写入隔离与恢复)支持在新主本地准备离线新卷，以及维护期间整组停服、清理运行证书和失败续作。旧主始终保持隔离。
- [x] [跨机传输与受限重入](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#跨机传输与受限重入)已接入采样端和替代 Agent。独立见证支持第四个客户端。预先登记的替代席只导入一次，受限 Patroni 副本不竞选、不接流。Docker PG17 实验经双向 TLS 回环复制真实离线卷到另一新卷并回放新增写入，见证和 DCS 使用模拟数据。
- [x] [三席单例任务调度](../../../deploy/ha-singleton/README.md#随写主切换的常驻服务)通过本席许可和 PostgreSQL 会话锁实现，支持严格同步下的一次性 ID 认领。真实 PG17 主备验证互斥、撤权及认领回放。
- [x] [替代席候选资格检查](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#替代席候选资格检查)支持加入后自动核验、重启续查及独立登记后使用新卷参与下一任期采样、受控提升和签名写入口核验。默认关闭。
- [x] [替代席跨过未当选的任期](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#替代席跨过未当选的任期)已接通连续签名校验、后续任期采样、提升和当选后的本机写主确认。Docker 严格同步 A→B→C 验证新卷 A 沿用原成员租约和数据库进程跟随 C。签名历史及后续当选确认由 Go 回归覆盖。
- [x] 控制器拒绝授权时记录具体原因，区分采样、仲裁、WAL、隔离、预留、提升和写授权失败。提升结果不明时停止自动重试。
- [x] [为未当选备库生成下一任期登记](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#为未当选备库生成下一任期登记)支持用一次交接签名生成采样与写入口配置，沿用已登记信任。生成与启用分开。
- [x] [独立控制器](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#为独立控制器生成下一任期登记)和[独立见证](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-witness.md#为下一任期生成见证登记)均可从同一签名交接档案生成下一任期配置。控制器核对两席登记，见证要求独立可信的设备映射和授权公钥。生成不重启服务。
- [x] [管理面新任期登记](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-management.md#跨任期更新管理目标)与[分主机启用](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#启用已核对的新任期配置)接通。管理面与见证交叉核对设备目标和证书，未当选备库及独立控制器启用前重验提案。运维先确认新写主，再依次启用。真实设备、多机 systemd 联合验收仍待执行。
- [ ] 独立主机验收替代席交接、受限 Patroni 注册、旧主长期隔离、下一任期候选授权及三席 systemd 任务接管。
- [x] [双入口写主探测](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-edge-admission.md#双入口独立确认写主)、S3 和单例任务专用 SQL/S3 端口已接入写许可。[隔离启动器](../../../deploy/ha-singleton/README.md)限制任务仅经本席中继访问，跨机故障验收单列。
- [x] [写主观测](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/internal/hapgprimary/leadership.py)在 SQL 探测前后复核 Patroni 角色、etcd 成员身份、维护状态和同步策略，观测冲突时拒绝写许可。
- [x] [永久数据删除](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#永久删除已停服的集群数据)已接入管理界面、Manager 和 Agent。三席预检通过后才持久化授权，按席记录完成状态，清理工作区后允许退出维护。
- [x] 最终版同机 Docker 串行验证严格同步 A→B→C、异步 A→B→新 A。每种策略均完成两次接管和两笔写入回放，原 A 保持停机。早先并行运行两个实验时，严格同步的第二次确认曾超过 10 秒授权窗口并拒绝放行，未延长授权。单例任务另用模拟 SQL/S3 入口验证撤权断连和拒绝重连。永久删除使用临时目录与模拟卷，尚未执行真实三机数据销毁。
- [x] 本地联合回归覆盖控制器在提交预留后被取消、严格同步候选落后及提升后丢失卷隔离。单成员 etcd 与双向 TLS 使用真实进程和连接，SQL、设备和提升使用模拟实现。无法确认提升结果时保留人工核对告警。
- [x] 两个本地入口独立检查应用和写许可，撤权时失效旧应用探测。PG17 单例任务实验验证撤权时断开活动 SQL、模拟 S3 上传并拒绝旧入口重连，后端中继退出后清理旧任务。
- [x] Manager 重启通过只读确认补记三席已完成的计划切换。缺少任一席完成记录、角色不符、维护中或执行租约仍有效时不提交。原请求不会重新执行。
- [ ] 联合验收节点控制器的 Patroni 权威角色。验证多数仲裁、时间线、候选复制延迟和旧主隔离。选主失败时告警并阻止不安全提升。
- [ ] 冗余入口独立检查应用就绪与写入归属。API 失效不能触发无关的数据库切主。单例任务须证明失去资格的旧端不能重连写入口或继续写 S3。
- [ ] 在独立主机验收计划维护、整组停服、重启、运行时删除和数据删除。维护中不得误拉起，部分失败保留项目与可续作记录，禁止提前返回删除成功。
- [ ] 关闭 Manager，分别注入主机断电、网络分区、etcd 失去多数、入口实例故障、备库落后、磁盘满、旧主返回。验证 Manager 重启只同步现状，不重复执行已经完成的操作。

**通过条件**是在满足仲裁、候选资格和隔离条件的同地域实验中，业务恢复时间目标为 **RTO ≤ 5 分钟**。无法安全提升时应阻止接管并记录失效原因。该数值为实验目标，正式承诺取决于实测。

## 7. P5 验证多副本和故障后的承载能力

项目设置可选填 [服务容量](../../../internal/contracts/project_capacity.go)，配置查询返回连接预算。CPU 和内存限制及支持的数据库池参数随 Compose 渲染。单机副本数与发布重叠用于预算。HA 私网应用支持在[单席启动时选择实际副本数](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#托管私网应用副本)，通过[迁移 053](../../../apps/manager/internal/store/migrations/053_ha_app_replicas.sql)保存本次运行数量，滚动发布沿用原值。运行中调整可使用[托管分批扩缩容](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#运行中分批扩缩容)。

[HA Edge](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-edge-admission.md)已接入实例和席位级并发限制、排队超时、排空互锁及可选 Auth 和 Storage 健康探测。双入口可静态分摊项目并发和每秒请求额度。峰值故障演练仍待执行。

[实验集群连续启动](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#连续启动实验数据库)已从写代理延伸到 PostgREST、Functions 副本和多席私网 Envoy。已用本地模拟接口验证应用缺席时阻止网关启动、网关响应丢失后恢复。[Auth、共享 S3 Storage 和 Supavisor](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#在新实验集群启用-authstorage-和-supavisor) 已接入启动、检查和清理。本地 Docker 已验证与真实 HTTPS MinIO 联合启动。副本一创建并覆盖对象，停止后副本二仍能读取最新内容，直接 S3 读取逐字节一致。跨主机故障及承载能力仍待验收。

- [x] 双入口独立探测故障与恢复，托管发布要求两端确认排空。

- [x] 可选私网上游按席排空，发布前检查三类副本最低数量，恢复前从上游探测业务入口。

- [x] 整体隔离维护窗口可连续逐席发布，从中断席位恢复并跳过已完成席。

- [x] 持久绑定排空 ID，确认后按目标版本恢复单席应用与本席网关。

- [x] 发布期间探测其他入口后排空单席网关，丢回执时继续对账。

- [x] 持久化发布席位与版本，管理页面按席提示中断后的恢复步骤。

- [x] 仅本席网关支持逐席停止和恢复应用，已在本机双 Envoy 验证另一席继续响应。

- [x] [按应用固定函数版本并逐席更新](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#按席位更新已有函数)，可回退，托管网关需要停机。

- [x] [各席位日志计数](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#按节点查看应用日志计数)支持节点显式开启、服务分类和部分结果。

- [x] 在[预检页](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md)按服务、路径、发布重叠、运维预留和失去一个故障域计算预算。通过后可临时预留。运行中调整受预留上限约束。
- [x] [同机应用实验](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/replica-lab.md)使用双网关、三个 PostgREST、双 Auth、双 Storage 和双函数副本，覆盖故障中写入对账、对象跨副本读写、旧版本摘除和回滚。另测两个 Supavisor 的两类连接、单活 Realtime 更换实例、原令牌重新订阅及补读。
- [x] 同机 64 并发下分别核对[突发故障](../../../tests/replicas/evidence/2026-12-13-peak.json)的 15,000 笔和[逐台排空重启](../../../tests/replicas/evidence/2026-12-13-rolling.json)的 24,000 笔。前者共重试 472 次，后者每客户端设 60 毫秒间隔、零重试。两轮均未叠加数据库切换。
- [x] 预检区分 PostgreSQL 后端重建与 Supavisor 客户端替换。用[同次故障的双组实验](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-lab.md#同一次故障对比重试策略)记录重试峰值、恢复时间与完整回执。[应用层复测](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/replica-lab.md#写入结果不确定时先查原键)分别统计 POST 与 GET，提交结果不明时先查原键。跨进程限流和真实连接池峰值见[实机 H5a](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-host-acceptance.md)。

- [x] 预检按席位拆分连接和资源余量。私网应用可[批量启动和复核](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#托管私网应用副本)，按同一份函数版本清单校验。
- [x] 在项目级增加资源和容量配置，保留 [compact 与 upstream](../../../apps/provisioner/internal/config/config.go) 的兼容路径。在[连接预算校验](../../../apps/manager/internal/project/configuration.go)中按实际连接路径覆盖各服务池、同时活跃的副本、发布重叠、重连与运维预留。
- [x] 网关、PostgREST、Auth、Storage、Functions 和 Supavisor 已接入应用席位。启用项目额度后，增加副本不会扩大项目限流额度。[入口热更新](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-edge-admission.md#在线调整并发与排队)保留当前连接、排空状态及速率窗口。
- [x] [后台任务防重复与 Realtime 单活接管](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#随写主接管的后台任务与-realtime)已接入节点安装器。常驻任务使用本机互斥和写主会话锁，一次性任务在严格同步模式按任务及运行 ID 持久认领。空白 HA 项目的 Realtime 由唯一获授权席位启动，各入口独立复核租户并在撤权时断开旧会话。单机路径不变。
- [ ] 多机联合验收网关、PostgREST、Auth、Storage、Functions 和 Supavisor 的跨副本身份、对象和项目级限流，验证后台任务不重复及 Realtime 写主接管、客户端重新订阅与补读。
- [x] HA [Functions 上传与托管回滚](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#按席位更新已有函数)已接入版本操作回执和发布摘要。[分席日志](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#按节点查看应用日志计数)返回部分结果，按显式事件 ID 做单次查询去重。单机接口保持兼容。
- [ ] 联合验证节点落后、滚动失败、回滚、日志去重和断连时的部分结果。
- [x] 已有 2 至 3 个本席网关时，支持托管入口下 PostgREST 和 Functions 手动扩缩容、分批排空、探针、过载限流和排队超时。[迁移 054](../../../apps/manager/internal/store/migrations/054_ha_scale.sql)保存原请求、替换网关和排空进度。
- [ ] 在目标峰值期间分别移除单个应用副本和整个最大故障域，同时验证数据库切换、连接重建和对象访问。
- [ ] 重做 P4 故障演练，覆盖应用与主库分处不同节点、升级中途断电、跨项目资源竞争和原主返回。确认无副本持过期制品接流量。

**通过条件**是丢失任一计划容忍的故障域后，剩余节点按约定负载持续满足业务吞吐、尾延迟和错误率目标。数据库切换窗口单列测量。未达标时调整瓶颈或增加容量并重测，不能根据容器数量推算实际吞吐。

## 8. P6 交付向导、迁移和区域恢复

- [x] `--mode cluster` 显示独立的三节点预检入口。管理员可配置席位、故障域、入口、复制与容量，核对 Agent 代次和程序摘要、空闲端口、资源及迁移来源。计划更改后旧报告失效，单机不发预检请求。
- [x] [独立单机副本实验](../../../tests/ha/evidence/2026-12-13-partition-standalone.json)从当前写主克隆数据库至空卷，校验后隔离启动，核对系统标识、根密钥、两名用户和 13 个确认键。副本写入对源库无影响。实验未切换业务流量。

- [x] 三节点方案支持管理员显式预留 15 分钟、重启后加载、释放、到期、逐节点复核和配置预览下载。[迁移 024](../../../apps/manager/internal/store/migrations/024_ha_reservations.sql)将端口与容量放在同一事务中。复核调用只读 mTLS 接口，迟到的回执不能恢复已释放的预留。
- [x] [配置暂存与回滚](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#暂存中断和重试)已接入三台运行时 Agent。[迁移 025](../../../apps/manager/internal/store/migrations/025_ha_stages.sql)保存各席位进度与原始预留，回执丢失时按尝试 ID 撤销全部席位，重启后继续清理。只下发无凭据的隔离配置，不创建集群。持久分配见 P3。跨主机网络、证书与正式启动仍需接入。
- [x] 五步向导支持往返编辑、查看草稿摘要和提交预检。
- [x] 集群模式已接入 [Nodes、Clusters、Backups](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md)、资源监控、逐席位进度和备份来源预检。单机创建路径保留。
- [x] [Storage 双向迁移](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-storage-migration.md)支持预复制、差异同步、封存、取消及交接。[PostgreSQL 17 隔离复制](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-postgres-migration.md)校验物理备份和系统标识。交接要求同项目、方向、计划和封存摘要的数据库回执。
- [x] [离线恢复](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-region.md)支持加密 Manager 快照与单项目本地完整恢复点，交叉核对修订和备份清单，隔离旧会话、邀请和任务。
- [x] [私有集群创建与续建](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#创建或续建私有集群)接入 Manager 和向导。支持从持久分配启动服务并复核网关。[在线 PG17 备份](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-postgres-migration.md#ha-在线基础备份策略)可通过独立定时器启用。
- [x] [双向迁移切换编排](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-cutover.md)串联对象预复制、停写、封存、数据库复制、启动检查和路由交接，交接后仅允许向前恢复。外部操作由站点适配程序执行。
- [x] [HA 地域恢复包](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-region-cluster.md)支持数据库及 S3 采集、无源站隔离还原和地域接管回执。恢复结果为数据库种子与独立对象租户。
- [x] Manager 通过迁移 055 保存版本化[集群备份策略](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-delivery.md#管理-ha-在线备份策略)，备份机核对数据库身份并安装或停用定时器。
- [x] [专用 Nginx 站点适配](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-site.md)和[异地三节点重建](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-rebuild.md)接入切换流程。已补充[安装升级与故障处置说明](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-delivery.md)。
- [x] [新地域控制器与独立见证](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-region-control.md)接入三节点恢复流程。默认固定 A 主库，复核两从回放、旧站隔离、etcd 任期和租约。失去证明后停止本地写服务。
- [x] [AWS 独立授权机](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-guard.md)、[受信应用部署](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-region-apps.md)和[分角色安装](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-delivery.md#地域角色安装)接入。入口和授权机分别复核，外部隔离、权限和应用停机仅在本地模拟环境联调。
- [x] 恢复集群可选择[同步选主](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-region-control.md#恢复后的自动选主)，在明确确认 A 已退出、两从可验证时接管一次，授权机校验见证修订并切换应用连接。
- [x] [迁移 056 与恢复集群登记](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-region-report.md)支持签名上报、过期与降级显示和退役。保留独立写授权。
- [x] 接入[三席位连续 WAL 归档和隔离回放](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-region-archive.md)。自动选主和归档默认关闭，须在首次重建前启用。
- [x] P6.4 已接入[地域离线包与分角色清单](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-delivery.md#地域角色安装)、[本机检查](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-region-check.md)和[停机系统盘升级回退](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-region-upgrade.md)。
- [ ] 现场配置独立密钥托管、权限、网络隔离及镜像。当前内置地域适配针对独立 EC2 实例和专用 IAM 用户，普通双向迁移使用[保留复制通道的站点适配](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-migration-guard.md)。
- [ ] 演练单机升集群和集群退回单机。验证非空本地 Storage 的预复制、写入排空、差异校验和后端交接。旧地址和签名身份保留。切换前后各注入一次失败，已有新写入时强制先同步或恢复。
- [ ] 模拟原地域、原 Manager、原入口和本地镜像缓存全部不可用，从异地恢复包及独立凭据在新地域重建。验证隔离、激活、域名切流和源站恢复后的防误写行为。
- [ ] 发布前补齐实际支持的安装参数、最低实测资源、升级路径、保护策略、故障处置、已知限制及验收报告。更新安装手册和 README 后开放集群创建。

**通过条件**是旧单机升级、新单机创建、新集群创建、存量双向迁移和无源站恢复均留有可复核报告。区域恢复单独公布 RTO 与 RPO。Manager 自身多副本、跨地域双向自动切换和全自动扩缩容另行评估。

## 9. 验收方法与发布记录

### 现有回归入口

实现阶段在仓库根目录运行以下检查。集成环境使用独立项目、凭据、端口和数据卷。

```sh
make test-go
npm run test --workspace apps/web -- --run
make lint
make build
bash scripts/test-install-supabase-manager.sh
bash scripts/test-install-nginx-proxy-agent.sh
bash scripts/test-acceptance-cleanup.sh
bash scripts/test-nginx-proxy-agent-restart.sh
```

在隔离 Docker 环境另运行 `bash scripts/run-acceptance.sh` 和 `make verify-function-log-pipeline`。带 `integration` 构建标签的测试需要相应实验环境及凭据，未执行或被跳过的测试单独列出。核对 [Makefile](../../../Makefile) 和 [单机验收脚本](../../../scripts/run-acceptance.sh) 的实际覆盖范围。

### 新增验证入口与证据

本机已交付以下验证入口，实机步骤另见[独立验收清单](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-host-acceptance.md)。所有破坏性演练仅针对明确指定的隔离实验节点。多个同宿主机容器可验证流程，物理故障域验收需使用独立资源。

| 验收脚本 | 场景 | 最小证据 |
| --- | --- | --- |
| `make test-local-recovery-points` | P2 本机文件后端与函数恢复点 | 两版物理备份、对象及扩展属性核对、函数回滚前后 HTTP 响应和损坏样本拒绝记录，见[文件与函数验证](../specs/2026-12-13-local-recovery-point-validation.md)及[写入协调与身份核验](../specs/2026-12-13-storage-coordination-validation.md) |
| [run-dr-acceptance.sh](../../../scripts/run-dr-acceptance.sh) | P2 加密副本和隔离恢复 | 恢复点、清单、对象完整性、读写、密钥、重启和故障重试。异机与异地另验 |
| [run-replica-acceptance.py](../../../scripts/run-replica-acceptance.py) | P5 应用多副本与会话接续 | 网关、RLS、逐笔写入、重试、P95/P99、对象、函数版本、连接池和订阅补读 |
| [run-ha-acceptance.sh](../../../scripts/run-ha-acceptance.sh) | P3 计划切换和 P4 接管 | 主库角色时间线、仲裁和隔离记录、入口探针、连接目标、确认写入核对、旧主重入 |
| [run-capacity-acceptance.sh](../../../scripts/run-capacity-acceptance.sh) | P0 新建与控制面升级后回放。P5 再加入滚动发布和故障域丢失 | 已记录服务版本、请求模型、吞吐、错误率、P95/P99、资源、连接数和写入核对。待增加池等待、复制延迟、重连峰值 |

- **测量业务恢复时间（RTO）** 时，从业务探针首次失败计至约定观察窗口内持续恢复读写和关键服务。记录首次成功和稳定恢复两个时刻。包含入口、连接池和客户端重连。无失败的演练另列。
- **核对数据损失（RPO）** 时，由独立压测端持久化每次成功确认的写入 ID 与时间，恢复后逐条比对。报告最后连续可恢复时间、丢失窗口、缺失 ID 数、重复写入和结果未知请求。数据库和整实例恢复分别统计。
- **压测前登记负载和目标。** 首轮恢复实验使用至少 10 GiB PostgreSQL 数据和 1 GiB 对象，覆盖 Auth、RLS、对象覆盖与删除、Functions 和 Realtime。再按实际业务数据量、读写比例、订阅扇出、目标峰值、允许尾延迟、错误率、RPO 和稳定观察窗口复测。未确定的指标不得填成生产承诺。
- **未通过关键验收时暂停发布。** 若旧版单机功能失效、两个主库同时可写、恢复清除已有数据、异地恢复仍依赖源站、项目身份改变、单个故障域离线后容量不足或隔离演练失败，先修复再重跑受影响场景。
