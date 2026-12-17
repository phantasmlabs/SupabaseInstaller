# Supabase 单机部署与高可用容灾双模式设计

> **历史草案** · 后续实施请使用 [2026-12-12 双模式部署设计](2026-12-12-supabase-deployment-modes-ha-dr-design.md)。新版将交付目标更新为三数据节点、一主两备和应用多副本。下文保留供追溯。

日期：2026-09-08

状态：规划草案。用户已确认保留当前单机完整部署，同时增加受管 Supabase 实例的高可用与容灾方案；本文中的具体接口和阶段目标供后续实现使用，不表示功能已经交付。

配套文档：[分阶段交付计划](../plans/2026-09-08-supabase-deployment-modes-ha-dr-roadmap.md)。

## 1. 产品边界

本次对象是 manager 管理的 Supabase 业务实例及其物理节点。manager 自身的多副本、元数据库迁移、多地域控制面不属于本计划。manager 停机不得阻断已经建立的业务 HA 集群自动切换。

保留三条互相独立的配置轴：

| 配置轴 | 取值与含义 | 兼容规则 |
| --- | --- | --- |
| 部署模式 | standalone：单节点完整部署；ha：同一实例跨节点主备 | 老实例和缺省创建请求均为 standalone |
| 服务预设 | LIGHTWEIGHT / STANDARD / FULL / CUSTOM | 延续现有服务选择语义；FULL 不等于 HA |
| 数据保护策略 | 不启用、协调恢复点、数据库 PITR | 单机和 HA 均可启用；HA 正式发布要求已验证的异机备份恢复 |

单机用户继续使用现有安装命令、Compose、Nginx Agent、项目目录和本地 Storage。启用备份不会自动迁移 Storage、改变密钥或增加数据库节点。HA 用户采用专用部署入口和校验，不通过普通配置 PATCH 改变拓扑。

第一版 HA 是应用单活、数据库主备。应用多活、数据库多主、自动跨地域双向切换、任意托管 PostgreSQL 的即插即用兼容性不在第一版范围内。

## 2. 当前实现约束

以下结论来自当前工作区，实际已部署项目的模板和镜像版本还需要按项目元数据检查。

| 现状 | 设计影响 | 代码入口 |
| --- | --- | --- |
| Project 尚无物理节点和部署成员模型；Manager 使用一个 Provisioner client | 增加逻辑实例、物理节点与部署成员映射 | [project.go](../../../internal/contracts/project.go)、[main.go](../../../apps/manager/cmd/manager/main.go) |
| 端口分配及待提交配置预留采用全局端口作用域 | 分配、探测、预留和释放全部增加节点维度 | [ports.go](../../../apps/manager/internal/store/ports.go)、[allocator.go](../../../apps/manager/internal/ports/allocator.go) |
| 数据库配置没有拓扑或 writer endpoint，SQL 操作依赖本地 Compose db | 将单机数据库生命周期与 HA 数据库适配器分开 | [configuration.go](../../../internal/contracts/configuration.go)、[runner.go](../../../apps/provisioner/internal/compose/runner.go) |
| 项目网关端口绑定 loopback，Auth Admin 默认访问 host.docker.internal | 跨节点请求通过对应节点的私有 Agent；入口经各节点 Nginx | [render.go](../../../apps/provisioner/internal/render/render.go)、[service.go](../../../apps/manager/internal/authadmin/service.go) |
| 初始化分支可能清理 PGDATA 和 db-config | 恢复、接管、加入备库必须使用独立路径 | [reconcile.go](../../../apps/provisioner/internal/runtime/reconcile.go) |
| 非空 Storage 阻止直接改变后端位置 | 本地到 S3 采用专门迁移操作 | [reconcile.go](../../../apps/provisioner/internal/runtime/reconcile.go) |
| 当前配置操作锁和本地文件锁不是 PostgreSQL 主库仲裁 | HA 选主和旧主隔离由专门组件负责 | [provisioner.go](../../../internal/contracts/provisioner.go)、[root.go](../../../apps/provisioner/internal/projectfs/root.go) |
| Backups 页面仍为 ComingSoonPage | 备份、恢复 API、执行器和 UI 均需交付 | [router.tsx](../../../apps/web/src/app/router.tsx) |

## 3. 目标架构

### 单机模式

继续由现有 Provisioner 在一台宿主机部署一套 Supabase。数据库和本地文件数据维持独立目录；新增可选备份执行器和恢复流程。默认节点适配器包裹当前 Provisioner URL，保持旧部署可用。

### HA 模式

- A、B 为两个不同故障域的物理节点，各有 Provisioner / 节点 Agent、原生 Nginx、应用制品和独立数据库磁盘。
- PostgreSQL 使用经过适配验证的 Supabase 数据库镜像、物理流复制和 Patroni。每个逻辑实例保持独立数据库集群，保留其角色、扩展和内部数据库。
- A/B 各运行一个 etcd 成员，第三个成员部署在独立节点 C。C 可较小，但必须有可靠持久化、时钟和网络，不与 A/B 共用同一个故障宿主机。不同项目使用独立 Patroni scope，可共享合格的 DCS 集群。
- 第一版 A 的应用服务活动，B 的应用服务预部署且禁止生产写入和后台任务。数据库主库成立后，由节点侧控制器协调应用启用和服务就绪；不依赖 Manager 在线。
- 提供稳定的数据库 writer endpoint 和活动应用入口。第一版入口集成使用已有高可用 L4/L7 负载均衡器，以主库身份、配置制品就绪和业务探针综合判断节点是否可接流量。入口独立于 A/B 单机故障域。
- API、WebSocket、数据库 session/transaction pool 和可选直连都必须有明确路由策略。复制通道在私网直连数据库，不经事务连接池。
- HA 中启用 Storage 时，使用独立高可用 S3 兼容存储。只在 A 上启动一个对象存储容器不满足条件；未启用 Storage 的实例无需为此引入对象存储服务。
- 同一实例两侧保持相同域名、项目身份、签名密钥、服务密钥、模板摘要和 Functions 发布版本。节点 ID、数据目录、私网地址、端口分配及观察状态属于节点级属性。

Patroni、etcd 和 Supabase 镜像的组合需要先通过兼容性实验。版本在实验后按镜像 digest 固定；恢复与故障切换过程中禁止自动解析新版本模板。兼容性实验未通过时，继续交付单机容灾，不开放 HA 创建入口。

### 数据保护与可用性的取舍

首个两数据节点 HA 档位明确标识为异步复制，显示当前复制延迟及可用备库状态；故障切换可能丢失未复制事务，不承诺零丢失。复制字节延迟与监测采样周期均纳入切换策略，不能把最近一次低延迟样本等同于零 RPO。

需要保护已确认事务的用户可在验证后选择同步策略；同步备库丢失可能阻塞写入。若要求单节点故障后仍维持同步冗余并恢复持续写入，应增加第三个数据库节点并验证选主策略。仲裁节点不替代数据副本。

## 4. 数据模型与兼容策略

新增独立部署模型，不把物理节点状态混入普通项目服务配置：

| 实体 | 持久化职责 |
| --- | --- |
| ProjectDeployment | project_id、mode、拓扑代次、默认成员/HA 集群引用 |
| Node | node_id、私有 Agent 地址、认证材料引用、能力、故障域、心跳和受信身份 |
| DeploymentMember | deployment_id、node_id、期望职责、观察到的数据库角色、配置/Functions 代次、就绪状态 |
| HACluster | Patroni scope、DCS 连接引用、复制策略、入口策略；主库观察值不成为另一个选主来源 |
| ProtectionPolicy | 项目备份仓库、保留期、保护级别、调度、归档配置和恢复凭据引用 |
| RecoveryPoint | 不可变恢复清单、完整性、数据库可恢复范围、对象恢复点和最近演练结果 |
| DurableOperation | 项目/部署/节点目标、命令标识、阶段、归属与心跳、请求摘要、观察结果和错误 |

所有数据库变化采用新增 migration，执行时选择连续版本号，不修改已发布 migration。现有项目回填 standalone 与默认节点，保留 ID、slug、域名、端口、密钥和配置版本。新 API 拒绝未知部署模式；老 API 不带字段时仅在创建阶段默认 standalone，普通 PATCH 缺省字段必须保留既有拓扑。

端口唯一性改为 node_id + port；项目各成员可分配相同端口，同一节点内仍严格互斥。待提交配置预留同步改造。域名仍为逻辑实例级唯一标识，HA 成员共同服务同一域名，不能被当成多个冲突项目。

远端 Agent 使用私网 mTLS、节点身份绑定及按节点轮换的凭据；保留本机私有 Compose 网络的现有接入方式。继续使用类型化接口，浏览器和 Manager 不获得 Docker Socket 或任意远程 shell。节点离线只影响该节点操作与状态，不使其他节点的管理页面整体失效。

## 5. 备份、PITR 与恢复契约

### 两类不同的恢复保证

1. 数据库 PITR：一致性基础备份加连续 WAL，可恢复 PostgreSQL 到已验证的时间范围。
2. 整实例协调恢复点：数据库边界、Storage 对象、配置、密钥及 Functions 制品经过协调采集，可恢复为一套相容实例。

第一版整实例恢复仅支持经过验证的协调恢复点。数据库 PITR 不自动升级为任意时刻的整实例 PITR，UI 必须分别显示能力和恢复范围。

### 必须保存的资产

- Supabase 所需的完整 PostgreSQL 数据库集群、角色、版本和扩展信息，以及基础备份对应的连续 WAL。
- db-config 命名卷中的外部密钥/自定义数据库配置，完整 JWT/API 签名身份、Vault/Realtime/Meta 密钥、数据库及 provider/Functions secrets。
- 项目元数据、已提交运行配置代次、模板文件与摘要、精确镜像引用、当前和保留的 Functions 回滚版本。
- Storage 实体对象及其路径/版本/大小/校验和；只有数据库 metadata 不算文件备份。
- TLS 证书和私钥、恢复所需入口配置、Agent 重建配置。节点自身证书可重新签发并绑定新节点身份。
- 加密恢复包的解密能力：支持独立恢复口令封装，不能只依赖已损坏源节点上的 Manager 主密钥。

日志与缓存单列保留策略，不阻塞业务恢复。函数日志采集器使用的 Provisioner 镜像等运行依赖必须可从恢复仓库/镜像仓库获得，不能依赖原机器预装镜像。

清单记录 project_id、slug、数据库 system identifier/timeline、基础备份 ID、WAL 边界、对象清单摘要、配置代次、加密密钥包摘要和制品摘要。全部必需内容上传并校验后，最后原子发布可恢复标记；半成品不可供恢复选择。清单和日志不含秘密明文。

### 本地与远端 Storage 一致性

本地 Storage 的协调恢复点先冻结相关配置变更，暂停并排空对象写入/删除及相关后台任务，再确定数据库恢复边界并获得对象文件快照。无原子文件系统快照时，在必要写暂停期间完成复制，展示预计维护影响。数据库始终通过受支持的备份方式取得一致性，不复制正在写入的 PGDATA 冒充备份。

对 S3 同样记录恢复点对应的对象版本，包含覆盖与删除记录。仅开启版本控制或复制不能证明任意时间点与数据库匹配。对象保留期至少覆盖所声明的整实例恢复范围；外部写入绕过协调机制时不发布完整恢复保证。

### 独立恢复流程

校验清单/密钥/版本/目标 → 建立隔离目标 → 恢复数据库与外部密钥 → 恢复对象和制品 → 验证业务 → 验证旧实例隔离 → 激活身份和入口。

恢复执行上下文必须显式区分 fresh、restore、standby_clone、rejoin。除 fresh 外禁止初始化分支清空 PGDATA/db-config 或生成替代项目身份。拒绝未经授权覆盖的非空目标。相同实例身份可以在隔离演练环境恢复，但在正式接流量前必须确保源实例不能继续生产写入。

演练实例保留逻辑项目身份，但运行资源必须使用 restore_id 独立命名：Compose project、容器标签、数据卷、网络、端口和代理配置均与生产隔离；或者使用独立 Docker daemon/VM。只更换目录不够，因为当前 Compose 以 slug 确定项目名。演练不发布生产 Nginx 站点，使用隔离的对象存储副本和网络，限制邮件、webhook、定时任务及外部调用。写入后的新主不能通过把入口指回旧副本来回滚；需要反向同步、重新克隆或再次恢复。

## 6. HA 操作与防脑裂

Manager 只编排节点、下发期望配置、调用集群管理接口和观察结果。自动选主由 Patroni/DCS 负责，节点侧通过经过验证的 watchdog/关机隔离等机制确保旧主不能继续写。Manager 自身的 operation lease 不能作为数据库主库资格证明。

计划切换：检查备库/归档/制品/入口 → 暂停冲突变更 → 发起一次集群切换 → 观察主库身份 → 验证应用与入口 → 记录结果。超时后查询原操作结果，禁止猜测失败并反向提升另一节点。

自动故障切换：仲裁与旧主隔离 → 候选资格检查 → 主库提升 → 应用激活与 writer 路由更新 → 业务就绪 → 接入流量。仲裁不足或无法保证隔离时停止不安全接管并告警。

应用单活也有节点侧降级流程：失去活动角色/有效资格时撤销入口就绪，停止应用写入者及后台任务，关闭旧连接池。旧节点可能经 writer endpoint 重连新主库，Functions 也可能直接写 S3，因此仅停止旧 PostgreSQL 或摘除负载均衡不够。新端应用激活前必须确认旧端应用停止，或完成覆盖整节点的隔离；Manager 离线和网络分区测试必须覆盖这一过程。

旧主恢复后按集群控制器执行 rewind 或重新克隆，以备库加入。保持新主角色，不自动抢回。维护/主动停止 HA 实例必须先通过集群维护协议，避免普通 stop 被自动故障转移抵消；删除集群需协调全部成员、备份保留和入口清理，不能套用单节点删除。

配置/Functions 发布采用项目级变更序列及成员代次：制品先分发和验证，再允许成员接流量。备机版本落后时标记为不可接管。密钥轮换和数据库升级采用专门协调流程，不能在故障切换中夹带版本更新。

Realtime 第一版单活，验证 PostgreSQL 17 复制槽 failover/synchronization 的实际兼容性；仅有物理副本不算 Realtime 验收。WebSocket 断线需要客户端重连；事件重放/补读由对应业务契约处理，不承诺切换时事件恰好一次送达。复制槽积压与 WAL 磁盘占用必须监控。

## 7. 存量单机升级与跨地域容灾

单机到 HA 是独立迁移操作：备份并验证恢复 → 准备 B/C 与入口 → 同步配置/密钥/制品 → 迁移本地 Storage（如启用）→ 克隆数据库 → 协调数据库生命周期交接 → 计划切换验证 → 开放自动切换。

本地到 S3：在线预复制 → 暂停对象写入 → 排空并同步差异 → 验证对象与 metadata → 提交后端变更。切换后的新写入使旧本地副本变旧，回退需要同步新数据；保留源文件用于恢复，但不把它标为随时可直接回切。

HA 回到单机同样是显式导出/恢复或停写交接，完成主库归属变更后再退役冗余节点。不能通过简单修改 mode 绕过数据库所有权检查。

第一版跨地域采用异地备份与受控恢复，不跨 WAN 拉伸同一选主仲裁集群，不自动双向回切。区域级故障必须能在源 A/B/C 与原 Manager 不可用时，用离线恢复包、新 Manager/Agent 和备份凭据恢复业务。

## 8. 发布与验收边界

- 单机在每阶段保持可独立安装、运行和升级；新增 HA 模块默认不开启。
- 两数据节点自动故障切换的实验验收目标为 RTO 不超过 5 分钟，起点为业务首次失败、终点为持续业务探针恢复。它是实验目标，不是当前承诺；测量要包含应用、入口、连接池及客户端重连。
- RPO 报告实际已确认但丢失的写入及复制模式；异步档位不标零丢失。备份恢复报告每个恢复点的实际保护时间、对象一致性和恢复用时。
- 首轮演练数据集：至少 10 GiB PostgreSQL 数据、1 GiB Storage 对象，并含 Auth 用户、RLS、Functions secrets、覆盖/删除对象和 Realtime 订阅。再用预期生产规模验证容量与恢复预算。
- 必测故障：进程异常、物理节点断电、主备网络分区、DCS 多数丢失、入口故障、备库落后、归档失败/缺段、磁盘满、旧主返回、Manager 停机及整个源区域不可用。
- HA 创建页面只在数据库兼容实验、防脑裂、业务切换与异机恢复全部通过后公开。单机备份功能可提前单独发布。

## 9. 官方资料

- [Supabase 自托管职责](https://supabase.com/docs/guides/self-hosting)：HA、备份与容灾需由自托管方实现。
- [Patroni 架构](https://patroni.readthedocs.io/en/latest/README.html)：数据库节点与 DCS 节点的职责及数量不同。
- [Patroni 复制策略](https://patroni.readthedocs.io/en/latest/replication_modes.html)：同步、异步和可用性的取舍。
- [PostgreSQL 故障切换](https://www.postgresql.org/docs/current/warm-standby-failover.html)：旧主隔离、重新加入及复制槽准备。
- [PostgreSQL 17 PITR](https://www.postgresql.org/docs/17/continuous-archiving.html)：基础备份、WAL 连续性与恢复边界。
- [pgBackRest](https://pgbackrest.org/user-guide.html)：备份、归档、恢复和仓库能力。
- [Supabase 数据库备份边界](https://supabase.com/docs/guides/platform/backups)：数据库备份不包含 Storage 实体对象；该平台页面不表示当前自托管已有托管备份能力。
