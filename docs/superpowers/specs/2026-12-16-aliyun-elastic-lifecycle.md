# V2 后续主线 · 阿里云单机起步与自动伸缩

首期只接入阿里云 ECS。保留现有 Compose、手工部署及独立 HA 路径。新安装显式选择弹性模式，初始只用用户的一台服务器 A，Manager 与控制器同机运行。无需常驻第二台管理机。旧站迁移沿用[迁移流程](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/k3s-migration.md)，单独安排停写窗口。

## 交付顺序

以下为按现有模块估算的 agent 工作量，每个单元指一次独立实现及本地回归，实际按验收结果调整。P0 后 P1 与 P2 可并行。真实付费测试另排。

|阶段|交付|本地通过条件|agent 工作单元|
|---|---|---|---|
|P0 策略和状态|统一集群身份、状态、操作记录、单写锁、预算、暂停与只读预演。默认关闭购买|异常指标、超预算、重复事件和重启均不误购或误删|2–3|
|P1 单机安装|在 A 安装 K3s、Manager、数据库、应用和监控，生成可调度的 REST 与 Functions 配置，预留系统和数据库资源|一台机器可完成业务读写和监控，无额外 ECS，原安装路径回归通过|3–5|
|P2 计算弹性|接入 KEDA、计算控制器、ECS 账本及私网引导。复用预制镜像与离线包，验证节点身份、镜像和业务探针|模拟云 API 配合 Docker K3s 完成 1→2→N→1。覆盖购买超时、加入失败、排空受阻、回执丢失|4–6|
|P3 Manager|配置地域、网络、镜像、规格、凭据引用、台数上限、预算和伸缩策略。展示预计动作、阻塞原因、费用预占与审计|用户一次配置后可无人值守完成计算扩缩，支持暂停、恢复、撤销未来购买授权|3–4|
|P4 自动高可用|单独管理两台持久核心节点，逐台加入 K3s server，建立跨主机数据库复制、仲裁与隔离、共享对象存储、入口切换及管理面恢复|在 Docker 中验证单写、故障接管、旧主回归、入口恢复、对账及中途失败回退|6–10|
|P5 安全缩回单机|显式允许降低可用性后回迁主库和必要状态，校验备份、数据、控制面及入口，依次移除成员并释放受管资源|逐步骤注入失败，验证不丢已确认写入、不释放最后有效副本、不删除 A，完成再次扩容|4–7|

## 首个可用版本 P0–P3

- 安装时预检 A 的资源、VPC 私网、交换机、安全组、实例配额、可信镜像和云权限。只保存授权引用。台数含 A，费用预占仅统计控制器管理的新增资源。示例上限 3 台，购买授权和预算由用户明确设置。
- [应用伸缩](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/k3s-autoscale.md)先增加副本。[计算控制器](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/k3s-compute.md)在持续高负载、目标副本增加且因资源不足无法调度时优先复用已有节点，再通过 [ECS 适配器](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/k3s-ecs.md)逐台购买。初期沿用连续 3 次扩容信号、12 次缩容信号、变更冷却 300 秒，采样间隔显式展示。配置错误、数据库瓶颈与镜像拉取失败不得触发盲目加机。
- 扩容流程为预占预算、持久化操作号、创建、私网加入、Ready、业务探针和流量验证。购买结果不明先对账。缩容先确认剩余容量及健康副本，再停止调度、排空、核验无持久状态、释放并核对云库存。仅释放本集群购入的专用工作节点。预算预占无法代替云账单告警。
- 单机 A 仍是故障点。两台或更多计算节点均不代表 HA。首版不承诺数据库写吞吐随节点数线性提高。突发流量存在购机和启动延迟，保留容量余量及过载保护。

## 高可用演进 P4–P5

由独立策略触发，接入前检查故障域、复制追平、存储、流量入口、备份可恢复性及额外预算。核心节点独立于临时计算池，不能直接交由工作节点回收逻辑删除。控制面从一到三经过两成员阶段，此时丢失任一成员都可能失去仲裁，失败时保留机器并停止破坏性动作。跨机数据库沿用 Patroni、见证和隔离路径，不复用单 Docker daemon 的测试池作为生产主从。

开启 HA 后默认保留三台核心机。允许回到一台须单独授权并接受单机故障风险及可能的维护窗口。缩容前验证 A 资源、数据库单写和应用入口，冻结拓扑变更，先回迁、对账和验证恢复点，再逐台变更成员并检查仲裁。身份或健康不明时保留资源并告警。

## 延后验收

本地只使用模拟云响应和隔离 Docker，不能证明真实 ECS 购买、计费与释放。P3 后单独授权测试 A 加一台按量节点的闭环。P5 后再安排跨可用区故障与异地恢复、独立发压机容量和长稳测试。其他云厂商适配不进入本轮。

## P0 实施记录

策略、操作账本与锁复用 k3s compute。[单机起步命令](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/k3s-compute.md#阿里云单机起步策略)已支持 initial-policy、plan、pause、resume。真实单节点 Docker K3s 验证了策略生成、未部署应用时保持原状、暂停、重启读取、恢复和事件记录。单节点必须同时满足 Ready 和可调度。模拟测试覆盖 1→2→3→2→1、购买回执丢失、异常指标、预算与初始主机保护。未创建或释放真实 ECS。

P1 尚需整合全套服务及资源预检。P2 尚需把真实工作负载、调度压力、节点引导和流量验证接入同一次本地演练。P3–P5 保持原计划。

## P1、P2 实施记录

新增[单机弹性安装](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/aliyun-elastic-single.md)，包括可选 Manager 和 K3s 引导、已有数据库接入、REST 与 Functions 部署、Prometheus、KEDA/HPA 以及中断续装。Ubuntu 主机级编排使用模拟测试，应用层使用真实 Docker K3s。仍需预先准备 PostgreSQL 项目和证书，不自动迁移原项目或修改公网入口。

[SQLite 实验](aliyun-elastic-sqlite.json)和[嵌入式 etcd 实验](aliyun-elastic-etcd.json)各完成一次 1→2→1。REST 从 1 份扩至 4 份并回到 1 份，Functions 保持 1 份。负载由 JWT 请求驱动，限制单节点 Pod 容量触发扩容。第二轮在工作节点启动前预置镜像，报告显式记录工作节点业务查询和回收后复核。真实调度与排空由 K3s 和计算控制器执行，ECS、SSH 和凭据检查使用本地替身。没有验证云上计费、购买释放或真实跨机性能。P3 为 Manager 统一配置和启停。

## P1 新库与 P3 控制面进度

[单机安装和 Manager 控制说明](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/aliyun-elastic-single.md)新增两条可选路径，沿用原有导入和 CLI 流程。

- P1 增加 --init-postgres。Docker K3s 实测 PostgreSQL 17 初始化、写入订单、重启、重复安装、PostgREST TLS 读取、Functions JWT 探针。它为私有应用创建空业务库及最小角色，不包含完整托管 Supabase 项目生成和已有项目迁移。
- P3 已接通 Projects 页面、受认证的 /api/host/compute、Unix 套接字、计算控制器与持久账本。支持预算及节点上限、暂停恢复、撤销购买、事件与待处理阶段。云厂商凭据和地域、机型、网络、镜像、首次购买授权仍由主机管理员预设，网页可在暂停且无受管工作节点或未完成操作时选择预先批准的 ecsTemplates。
- 真实 Manager 在回环端口连接 Python 控制接口，验证策略变更、拒绝旧版本提交、重开账本生效。该项使用模拟云配置与同用户套接字，未启动 ECS。Ubuntu systemd 和容器跨 UID 通信仍待实机验证。

- P1 新增独立的 --init-supabase 模式。Docker K3s 重启后验证了 Auth 设置、Storage 桶列表、Realtime 租户健康、数据库迁移、REST 和 Functions。服务固定在初始节点，本次没有覆盖公网网关、Manager 项目登记或多机容灾。
- P3 模板切换已通过 Manager 登录、Unix 套接字、预算变更和账本重开测试。尚未实测阿里云询价、新购、入网、释放及账单核对。

## 连续计算扩容和核心机保护

- P2 [三节点报告](aliyun-elastic-three.json)记录一次 Docker K3s 1 → 2 → 3 → 2 → 1。两个工作节点都通过独立订单查询，REST 峰值 6 份、Functions 1 份。每次变更后重新加载账本，回收后探针和清理通过。ECS 和 SSH 仍由本地适配器模拟。
- P4 [核心节点登记](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/k3s-compute.md#三台核心机的计算回收保护)在另一套 Docker 环境实测三个 K3s server 顺序加入。计算控制器拒绝未登记的控制面拓扑，三台身份绑定后可重开账本。尚需接入持久核心机自动购建、数据库复制和故障隔离、共享存储及入口与管理面恢复。当前不能据此宣称整站 HA。

## P4 持久核心机扩建

[核心机扩建命令](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/k3s-compute.md#自动创建两台持久核心机)接入独立授权、双可用区新增计划、创建前预算与镜像校验、释放保护、逐台加入、身份登记和中断恢复。必须显式启动，完成后保持计算池暂停。本地 Docker 模拟丢失第一次创建回执和第二次加入回执，真实 K3s 控制面由一台增至三台。未在云上验证实例创建、地域及网络、SSH 和费用。控制面扩建只覆盖 P4 的一个环节，跨主机数据库、共享存储、入口与管理面接管仍待集成。

## P4 核心机数据库复制

[core-postgres 部署流程](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/aliyun-elastic-single.md#p4-在两台已登记的核心机上建立-postgresql-物理备库)在登记的两台核心机上建立 PostgreSQL 17 物理备库，支持显式开启 ANY 1 同步提交。本地 Docker 独立验证了 Supabase 与轻量模式。每组使用三台 K3s server，先写入订单，建立双备库，再停掉一台备库 Pod，确认主库继续提交且另一台回放。恢复后重复安装并写入新订单，两台备库均查询到四条记录。覆盖备库进程中断，未模拟整台主机故障。主库隔离、选主、故障后的入口切换、旧主回归、对象与管理面恢复尚未接入此流程。

## P4 数据库故障自动接管与旧主回归

[部署和演练说明](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/aliyun-elastic-single.md#p4-数据库进程故障接管)。单一常驻控制器在三台核心机仍可达时执行本地目录隔离、WAL 对比、不可变选举记录、提升、双备库重建与原 PostgreSQL Service 切换。旧主机使用新目录重新加入，已隔离的数据保留。该控制器只对本项目的同步物理复制生效，不接管已有 Patroni 集群。

|本地 Docker 三节点故障场景|轻量 PostgreSQL|Supabase 初始化库|
|---|---|---|
|将主库 Deployment 缩到零，观察接管和旧主机回归|通过|通过|
|快速停止 PostgreSQL 并注入启动失败，丢弃提升回执，每步从账本重新构造控制器|通过|通过|
|在第二种场景中通过原 TLS 写入口提交 44 号订单，核对三份库均有 42、43、44|通过|通过|

故障注入仍保留三台 K3s 主机和可读控制文件。整机宕机、旧主不可达、无法证明干净停机时停止提升。尚未覆盖独立云端隔离、共享对象存储、Auth / Storage / Realtime 随库恢复及管理面跨机恢复。当前入口切换需要先重建两台备库，测试未测量大库恢复时长。

## P4 节点网络分区与旧主回归

[独立管理通道](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/aliyun-elastic-single.md#可选的独立管理通道与节点断网接管)支持备用 K3s API 和按 UID 绑定的独立 SSH 管理地址。故障域外保留单一控制器和账本。轻量库和 Supabase 初始化库分别在 Docker 三节点通过以下演练。

1. 初始写入 42，健康采样后提交 43，双向阻断主库所在节点的 eth0，确认旧主容器仍运行。通过幸存节点 API 和 Docker 管理通道执行隔离。
2. 撤销旧主启动标记、核实停机、提升并故意丢弃提升回执。通过原候选恢复，在旧主仍断网时使用原 TLS 写入口提交 44，保持一主一同步备库。
3. 恢复网络，旧主机通过新目录回归，三份数据库均含 42、43、44，控制器重新进入已验证的监控状态。

首次直接移除控制面租约持有者的网卡触发 K3s PID 1 退出，没有获得独立隔离凭据，未通过。上述通过场景使用未持有该租约的节点并保留网卡。整机断电、管理通道同时不可达、控制器自身故障、真实 SSH 与云端电源隔离仍未验收。该轮只覆盖数据库。后续应用联合演练见下文。

## 第三方登录纳入 P1 至 P5

[登录连续性与验收计划](2026-12-16-k3s-social-continuity.md)将现有微信、微博、支付宝、淘宝登录纳入同一条主线。P4 同时检查数据库、登录配置、会话、对象、网关及管理面，P5 的释放前检查包含身份映射和刷新令牌。K3s 专属项目绑定和双网关已接入，真实渠道验收单列。


## P4 应用及第三方登录联合接管

[部署与联合演练](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/k3s-social-gateway.md)覆盖现有 Manager 的 K3s 项目绑定、独立管理接口、双网关、双向 TLS 和共享的一次性授权记录。三台 Docker K3s 节点中，主库与第一台网关所在节点断网后，通过另一台网关完成微信、微博、支付宝、淘宝的模拟回调，拒绝重复回调，核实 GoTrue PKCE 会话。旧主离线期间原 TLS 服务可写，原密码用户可刷新，MinIO 共享对象逐字节一致，Realtime 租户健康。旧主回归后订单和复制状态一致。尚未验证真实平台、浏览器公网入口和 Manager 失去持久卷后的恢复。

## P5 主动降级和再次扩展

[安全缩回操作](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/aliyun-core-shrink.md)以维护窗口、明确授权和可恢复的备份为前提。先使用 social-resize single 将管理和登录服务归位，再将数据库迁回初始节点 A，按成员逐台退出，最后确认单机写入。重新扩展后恢复同步复制和第二个网关。计算池自动扩缩不触发此降级过程。

轻量库已在隔离 Docker 中完成三台缩至一台、单机写入、重新加入两台新节点并恢复同步复制。云实例释放和站点专属恢复检查使用测试替身。真实 ECS 计费、释放保护、磁盘迁移、异地备份恢复及多机容量待独立验收。
