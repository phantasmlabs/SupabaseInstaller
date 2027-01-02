# 双模式安装器并行实施计划

**2026-12-15 主线复核**　[原始路线图](2026-12-12-supabase-deployment-modes-ha-dr-roadmap.md#2026-12-15-按原计划复核)已将现场验证与功能分列。新增节点备份、对象历史、隔离恢复、三席换证、停服快照、Functions 历史回收与双向迁移的写入隔离。

**2026-12-15 P6.4**　[地域离线包](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-delivery.md#地域角色安装)、分角色部署检查、离线升级回退和本地回归入口 `make test-ha-delivery` 已接入。独立主机报告、压测与地域 RTO/RPO 仍待实测。

**2026-12-15 P6 功能进度**　P6.1 已接入[私有集群创建与续建](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#创建或续建私有集群)和独立在线备份定时器。P6.2 已接通[迁移切换编排](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-cutover.md)。P6.3 已支持[本地恢复点和 Manager 还原](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-region.md)、[PG17 和 S3 异地还原](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-region-cluster.md)与地域接管回执。已接入[Manager 备份策略](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-delivery.md)、[专用 Nginx 站点](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-site.md)和[三节点恢复](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-rebuild.md)。[新地域控制器与见证](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-region-control.md)、[AWS 授权机](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-guard.md)、[应用部署](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-region-apps.md)和[分角色安装](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-delivery.md#地域角色安装)已在本地串联。已接入[一次同步接管](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-region-control.md#恢复后的自动选主)、[Manager 登记](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-region-report.md)与[连续归档](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-region-archive.md)。现场配置、故障演练与 P6.4 生产发布仍待完成。

**2026-12-14 P5 功能进度**　P5.1 至 P5.4 已接入项目容量、[单例任务和 Realtime](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#随写主接管的后台任务与-realtime)、[托管发布与回滚](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#按席位更新已有函数)、[分批扩缩容](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#运行中分批扩缩容)及[入口限额热更新](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-edge-admission.md#在线调整并发与排队)。后文保留历史批次记录。P5.5 故障演练、跨机联合验收和压测暂缓。实际恢复能力和容量仍待测量。


2026-12-13 · [原始路线图](2026-12-12-supabase-deployment-modes-ha-dr-roadmap.md) · [本地结果](../specs/2026-12-13-local-ha-validation.md) · [独立主机验收](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-host-acceptance.md)

目标是用同一个 Manager 管理单机和集群，保留单机安装、升级和操作方式。以下编号对应原路线图各阶段未勾选项的出现顺序，共 26 项。每行是一个交付目标，可能包含多项实现和验收。已在本地完成的子任务不代表整行通过。

## 调度方式

最多三个子 Agent 同时开发，主线程负责共享契约、迁移编号、接口接线、回归和记录。每批先明确接口和兼容路径，各线分别提交可调用功能及故障用例。某线提前完成即领取下一个依赖已满足的任务，无需等待整个阶段结束。涉及同一文件的改动交给同一负责人合并，避免并行改写同一份部署状态。

| 批次 | 数据与恢复 | 运行时与流量 | 管理端与应用 | 汇合时必须验证 |
|---|---|---|---|---|
| 前批已交付 | 未选中历史回收，保护当前版本 | Envoy 关闭监听、等待连接结束、超时可重试 | Edge JWT、短时测试凭据、旧版升级 | 新旧身份不混用，鉴权失败不执行代码，回滚和删除分离，长请求完整返回 |
| 第一批 | P2.1 仓库适配和演练记录 | P3.4 Supavisor 入口与真实连接观测 | P5.1 连接预算和 P6.1 向导预览 | 仓库不可用时保留进度，排空不确定时拒绝维护，预算不足时禁止创建 |
| 第二批 | P2.3 对象历史和写入隔离 | P3.2 证书轮换、P3.5 双入口重连 | P5.3 多节点制品与日志汇总 | 新旧证书交接，客户端重新连接，节点落后不得接流量 |
| 第三批 | P2.4 恢复、克隆和重新加入 | P3.3 隔离旧主与 P4.1 节点控制器 | P5.2 Auth、Storage、Realtime 服务接入 | 不覆盖旧卷，未证明旧主隔离不得提升，后台任务保持单活 |
| 第四批 | P2.5 隔离恢复和 P6.3 区域重建 | P4.2 单活保护、P4.3 集群维护与退役 | P5.4 动态配置、滚动发布、手动扩缩容 | 旧实例无法写入，维护期间不误拉起，变更失败能续作 |
| 第五批 | P6.2 双向迁移和数据追平 | P4.4、P5.5 故障脚本和采证 | P6.1 完整操作界面、P6.4 发布材料 | 先在隔离项目证明回退边界，再独立完成实机、容量和区域验收 |

批次表示优先次序。P0、P1 的实机复测可在环境可用时独立运行。P2.2、P3.1、P3.6 和后续故障测试的脚本、数据标记与断言可以提前编写。当前不执行跨机操作或压力测试。

## 第一批交付和依赖

- P2.1 已交付[挂载目录增量同步、轮询与演练历史](../../operations/isolated-recovery.md#增量同步到已挂载的仓库)。下一步把同步进度、失败和副本完整性接到节点状态，另行验证异地挂载故障。
- P3.4 已交付[受控 TCP 入口](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/apps/provisioner/internal/hapooler/ingress.go)和真实 SQL 排空演练。下一步由 Agent 持有维护租约、控制全部副本并核对旁路，再接 P3.5 双入口重连。
- P5.1、P6.1 已交付[席位明细和分步预检](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md)。项目运行时配额、完整管理界面与生产创建仍待接通。

## 第二批交付和依赖

- P2.3 已实现[本机恢复点对象对比](../../operations/isolated-recovery.md#比较两份恢复点中的对象)。仍需接入外部对象历史、后台任务与直接写入隔离。
- P3.2 已支持生成按角色区分的双 CA 根证书集。下一步为三席收集受信回执，分批重载后再移除旧 CA。
- P3.4、P3.5 已实现同进程多入口联合维护。仍需跨节点租约、旁路封禁和双入口重连。
- P5.3 已接入[批量启动和复核](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#托管私网应用副本)。后续并行推进多文件制品、节点日志汇总及第三批的恢复模式分离。实机验收和压测单列。

## 第三批交付和依赖

- P2.4 [停库恢复卷核验](../../operations/isolated-recovery.md#核对并停库)已接入 CLI。克隆和重新加入仍需分别处理已有数据和中断恢复。
- P3.2 节点可以暂存两份已安装证书的双 CA 记录并验证摘要。下一步接 Manager 下发、回执持久化、分席重载与退役。
- P4.1 已实现写主观测和切换准入判定。仍需接入连续控制、可信隔离设备和候选回放证据，当前不能自动切流。
- P5.3 [按席位汇总日志计数](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#按节点查看应用日志计数)已接通安装脚本、Agent、Manager 和界面。仍需多文件制品、完整日志去重与滚动回退。
- 上批遗留的外部对象版本、写入隔离和跨机连接池维护仍开放。多机验收与压力测试继续独立安排。

## 第四批交付和依赖

- P2.4 [备库启动](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#克隆和管理-bc-备库)已区分首次克隆与已认领卷重入。下阶段处理分叉旧主的修复与重新加入，禁止自动清空卷。
- P3.2 Manager 可以对两套已安装的同席证书发起双 CA 暂存与复核。三席必须全部确认暂存才能进入只读复核。仍需两代证书并存的持久状态、更新入口、分批重载和退役。
- P4.1 节点持续核验并提供可撤销写入许可。后续需让实际入口消费撤销信号，并由可信设备提供隔离证据。
- P5.3 [多文件函数](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#私网函数版本管理)已覆盖上传、加密、摘要、选择、下发与只读加载。当前切换仍需停机。下一步按应用代次固定制品，再实现逐席排空、回滚和旧文件回收。
- P2.3 外部对象版本和写入隔离、P3.5 双入口重连、P5.2 其他应用服务仍开放。实机和负载验收另列。

## 第五批交付和依赖

- P2.4 旧主停库后可只读核对卷、角色、时间线和修复前提。未运行 pg_rewind。下一步先用隔离副本验证修复预演和恢复路径。
- P3.2 [候选证书准备和复核](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#准备轮换候选证书)已接通 Manager、Agent、SQLite 042 和界面。仍需逐席重载、失败回退及旧代退役。
- P4.1 私网 TCP 写入口已消费可撤销许可，默认不启动。真实隔离证明、Agent 生命周期与生产流量接线仍开放。
- P5.3 [逐席更新和回退](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#按席位更新已有函数)已接通 SQLite 043、管理接口和版本页。托管网关必须停机。下一步让网关逐席摘除旧实例并验证新实例，保留旧制品直到引用归零，再回收节点文件。
- 前批未完成的对象写入隔离、双入口重连、其他业务服务与迁移流程仍按下表推进。真实多机、区域灾备及容量验收继续单列。

## 第六批交付和剩余范围

按下表完整验收标准，26 项仍未全部闭环。P0.1、P1.1、P4.4、P5.5 主要等待独立主机或故障复测。其余 22 项还需实现、集成或发布材料，分布为 P2 五项、P3 六项、P4 三项、P5 四项、P6 四项。各项规模不同，不据此估算工时百分比。

- P3.2 完成三席本地证书轮换和逆序恢复演练。下一步接入实际进程重载及失败后的状态核对。
- P3.3 完成旧主只读修复预演。还需可信快照采集、实际修复、跟随及重入。
- P4.1 接入 Agent 单任期写入口。还需可靠隔离、自动决策和新任期交接。
- P5.3、P5.4 增加仅本席网关和逐席人工回退路径。还需上游自动摘流、单副本控制和发布中断恢复。

后续并行推进证书重载、旧主快照采集、写入口交接和发布恢复。独立保留异地恢复、多机故障矩阵与压测验收。

## 第七批交付和依赖

| 工作 | 本地可用范围 | 下一项依赖 |
|---|---|---|
| P3.2 | PostgreSQL 相邻证书阶段重载、握手复核及失败回切 | Agent 串行调度、Patroni 与 etcd 重载、复制客户端重连 |
| P3.3 | 将已停库的可信副本采集到独立快照，供旧主只读预演 | 在线来源及异机传输、真实修复、跟随与重入 |
| P4.1 | Agent 先撤销旧监听再接受人工授权的任期交接 | 持久防回放、独立隔离证明和自动提升 |
| P5.3、P5.4 | 持久化最近发布的席位，即使应用已停也能查看下一步 | 真实上游摘流控制、健康门槛和自动续跑 |

以上为子功能。实机、故障复测和负载验收继续单列，完整目标计数不变。

## 第八批交付和依赖

| 目标 | 已完成的本地功能 | 后续工作 |
|---|---|---|
| P3.2 | 三席 PostgreSQL 证书轮换、断点识别、逆序回退 | 将可信本地调用接入跨 Agent 协议，覆盖 Patroni 和 etcd |
| P3.3 | 只在独立新卷上执行 pg_rewind，保留原卷 | 校验修复副本、建立跟随、受控换卷和重入 |
| P4.1 | 授权与撤销状态持久化，单实例锁和重启拒绝回放 | 专用可写挂载、独立隔离证明、自动切换 |
| P5.3、P5.4 | 管理页面可在确认摘流后探测其他席，事务核验并排空本席网关 | 接入外部上游控制、自动恢复应用和网关、剩余容量检查 |

多机、异地及负载验收保持独立。单机默认安装流程未变。

## 第九批交付和依赖

| 目标 | 本地功能 | 下一步 |
|---|---|---|
| P3.2 | Manager 单席调用、Agent 本地逐步授权与 SQL 握手 | 接入三席任务和持久化进度，验证跨机 mTLS |
| P3.3 | 从修复副本生成独立跟随卷，在隔离环境验证真实流复制 | 跨机 TLS、受控换卷与重新入群 |
| P4.1 | 安装器提供独立持久写目录和显式开关，节点身份仍只读 | 实机预检与重启、隔离证明和自动提升 |
| P5.3、P5.4 | 受保护排空后可确认恢复单席应用和网关，重试不停止替代应用 | 上游控制及容量检查、连续多席编排 |

本批未改变单机默认安装。三机、异地与负载验收继续独立记录。

## 第十批交付和依赖

| 目标 | 本次功能 | 未完成部分 |
|---|---|---|
| P3.2 | 三席 SQL 证书预览、分阶段执行、SQLite 断点和回退保护，接入 API 及管理页 | 多机 mTLS 验收、Patroni 和 etcd 轮换 |
| P3.3 | 独立副本交接检查，从库重启前后核对两轮回放 | 生产卷交接、跨机 TLS 及受控重入 |
| P4.1 | 独立签名隔离证明校验、候选排序及提升后复核 | 实际仲裁观测、隔离提供方、原子提升执行器 |
| P5.3、P5.4 | 隔离维护窗口连续逐席发布，支持从已排空席位恢复 | 外部流量联动、在线容量与健康门槛 |

本批未开放生产自动提升。真实主机故障矩阵与压测仍单独验收。

## 第十一批交付和依赖

| 目标 | 已实现范围 | 尚需完成 |
|---|---|---|
| P3.2 | etcd 单席相邻阶段切换与回退，核对客户端和成员 mTLS | 三成员真实仲裁、托管容器生命周期、Patroni 轮换 |
| P3.3 | 隔离新卷内原子切换 PGDATA，异常时回到停库副本或隔离待查 | 生产卷接管与跨机重入，禁止复用演练 WAL |
| P4.1 | etcd 线性一致空位及历史观测、受保护提升流程 | 真实副本探针、隔离服务和原子认领提升适配 |
| P5.3、P5.4 | 可选私网上游、实际 HTTP 探测与摘流、最低副本数检查及界面入口 | 多实例上游、全链路联调、故障下实际容量与压测 |

实验上游仅通过额外 Compose 文件启用，单机安装和隔离批量发布保留。真实故障域验收继续单列。

## 第十二批交付和依赖

| 目标 | 本地功能 | 未完成部分 |
|---|---|---|
| P3.2 | PostgreSQL 与 Patroni HTTPS 共用证书时联合重载、复核与失败回退 | 接入实际 Agent 的进程管理和三席调度 |
| P3.3 | 只读旧主与可信快照重新生成独立跟随卷，TLS 复制和交接检查 | 对接托管进程启停与观测，完成生产换卷 |
| P4.1 | 旧主任期内建立副本基线，空位期复核 SQL 回放及 /sync 历史 | 跨 Agent 的可信采样汇聚、隔离服务及提升执行 |
| P5.4 | 持续探测和失败摘除、双入口 Compose 配置、发布前双端排空确认 | 外部负载均衡及跨宿主机故障验收，峰值容量实测 |

双入口是可选配置，单机安装默认不启用。两容器同机验证不构成独立故障域验收。

## 逐项工作和完成标准

| 编号 | 可独立推进的工作 | 依赖与完成依据 |
|---|---|---|
| P0.1 | 旧安装升级前后比对容器、镜像、卷、密钥和 Agent | 独立 Ubuntu 升级，已有单机项目零重建、零非预期变更 |
| P1.1 | 断连时按节点隔离操作和重试 | 独立节点掉线，其他项目配置、启停和函数发布仍可用 |
| P2.1 | 远端仓库读写、连续归档、校验状态和演练记录 | 本地替身测试断点续传、摘要错误、跨节点凭据隔离，再接异地仓库 |
| P2.2 | 归档保留、过期清理、时间线和恢复窗口 | P2.1 后实测持续写入、仓库断连和追赶，给出可恢复范围 |
| P2.3 | Storage API、后台任务及直接写入隔离，对象版本、密钥、TLS、入口资产清单 | 验证覆盖和删除可追溯，缺少任一必要资产时拒绝激活 |
| P2.4 | 将 restore、standby_clone、rejoin 与首次初始化分离 | 复用现有物理备库克隆；新流程在任意中断点保留 PGDATA 和 db-config |
| P2.5 | 用独立凭据在隔离项目重建，禁用生产外发 | P2.3、P2.4 后断开原节点和 Manager，核对同名项目互不影响 |
| P3.1 | 导出 PostgreSQL、Patroni、etcd 的版本、镜像摘要和运行证据 | 三故障域实测角色、扩展、复制槽、归档和初始密钥 |
| P3.2 | 检查私网联通、双信任切换、到期和吊销 | 证书分批更换后复核数据库、Patroni、etcd 与业务入口 |
| P3.3 | 跨机私网、隔离旧主、重新加入、持久卷备份退役 | P2.4、P3.2 后与 P4.1 联调，应用重建不改变数据库角色 |
| P3.4 | 接通 Supavisor 入口、客户端计数、停止确认、维护脚本和恢复流量 | 已有编排和脚本；换成真实控制器后验证中断、密码轮换和管理 SQL |
| P3.5 | 双代理覆盖内部服务、管理 SQL、两类连接池及可选直连 | P3.4 后逐路径验证超时、查询结果、断连重建和回切 |
| P3.6 | 同步与异步复制策略、逻辑槽、Realtime 续订 | P5.2 后验证无合格备库时行为，实测延迟和已确认写入损失 |
| P4.1 | 由节点依据仲裁、时间线、延迟和隔离证明决定提升 | P3.3 提供隔离能力；缺少证明时拒绝提升并告警 |
| P4.2 | 应用就绪与写入归属分开判断，单例旧端失去写权限 | P4.1、P5.2 后验证 API 故障不切主，旧端不能写数据库或 S3 |
| P4.3 | 持久化维护意图，分组停启、运行时删除与数据删除分离 | P2.4、P4.1 后模拟断电重入，不能误拉起或提前报成功 |
| P4.4 | Manager 离线故障演练及重开对账 | P4.1–3 后独立主机测断电、分区、失去多数、磁盘满、落后、入口故障与旧主返回 |
| P5.1 | 项目级资源配置，按副本、路由、发布重叠和重连预留计算连接预算 | 保留 compact、upstream；边界及超过容量的配置需有测试 |
| P5.2 | Auth 会话与限流、Storage 共享对象和单例任务、Realtime 单活接管 | 在现有 REST、Functions 多副本基础上，分别验证身份一致、任务不重复与故障接管 |
| P5.3 | 函数制品、发布记录、滚动回退、按节点汇总日志 | 多文件、节点清理、按席滚动及回退均已接入，断连部分结果和日志去重待跨机验收 |
| P5.4 | 从网关停机排空扩展到副本摘流、配置热更新、过载限流、排队和手动扩缩容 | P5.1、P5.2 后压测移除单副本和最大故障域的剩余容量 |
| P5.5 | 在发布和跨项目资源竞争下重跑 P4 故障矩阵 | P4.4、P5.3–4 后实测旧制品隔离与升级中断恢复 |
| P6.1 | 双模式创建向导、节点与故障域、策略、备份、进度和监控 | 可先做只读预览；创建动作依赖 P2–P5 有相应的运行与恢复能力 |
| P6.2 | 单机升集群、退回单机，处理对象预复制、排空、差异校验和入口交接 | P2.3–5、P4.3 后验证身份和地址连续，有新写入时先追平或恢复 |
| P6.3 | 异地恢复包、独立凭据、镜像重建、激活和域名切换 | P2.5、P4.2 后模拟整个原地域不可用并阻断源站误写 |
| P6.4 | 安装参数、最低实测资源、升级、故障处置、已知限制和验收报告 | 汇总 P0–P6 实机与压测证据后开放生产集群创建 |

## 记录规则

本地每批保留测试命令、运行范围、失败与重试结果、清理确认。仅有接口、模拟控制器或单机多容器测试时，保留对应实机任务。尚未测得的吞吐量、RPO、RTO 和故障切换时长不作为产品承诺。
