# V2 弹性部署主线

2026-12-16 · 规划基线，P0 开始实施。现有单机和 HA 安装、升级、回滚、认证与数据格式保持兼容。以下为目标，未交付的能力不得作为现有功能对外承诺。

## 产品路径与边界

- 默认一台已有 Linux 主机，保留 Compose 安装方式。新运行时先显式选择。单机提供进程恢复、备份和恢复演练，无法抵御整机丢失。
- 增加第二台后可分担应用负载和建立主从复制。没有可靠仲裁与旧主隔离时禁止自动晋升。三台及以上验证独立故障域、控制面多数派、数据库仲裁和故障后容量，达标才开启 HA。保留 Patroni、独立见证、写入口和既有备份恢复链路。
- 计算与数据库独立扩展。优先扩无状态应用，再按资源缺口增减计算节点。缩容前摘流、排空并复核，不自动撤销 HA、删除持久数据或回收用户自带主机。数据库读副本按延迟和连接预算加入，写分片继续隔离实验。
- 通用接入已有主机。按云厂商逐个适配创建、查询、释放、网络、卷、负载均衡和存储。未适配能力明确不可用。默认禁止付费操作，显式配置授权、地域、节点上限和预算后才可购买，凭据只存引用。跨云可部署不保证跨云同步复制延迟。
- Manager 管理期望状态、变更和审计，Agent 负责受管执行。不同运行时复用身份、证书、权限和恢复约束。每个工作负载只有一个副本控制者。K3s 控制面与 Patroni 仲裁隔离，迁移前检查端口、网络、卷和资源冲突。

## 主线、依赖与估算

以 agent 小时计，一个 agent 独立工作一小时计 1，三个并行一小时计 3。含实现、评审、自动化测试及修复。以下为初步工作量区间，不代表交付时限，外部审批、云资源等待和长稳观察另计。每阶段按实际结果重估。最多三个子 agent 并行，主 agent 负责集成。

|阶段|依赖|交付与退出条件|建议并行子 agent|agent 小时|
|---|---|---|---:|---:|
|P0 兼容解耦|现有代码|已有节点资源、单机运行时与 HA 应用接口接入真实路径，替身可测，旧默认行为通过回归|3|2–5|
|P1 K3s|P0|可选单机安装、离线镜像、节点加入、应用发布和回退。Compose 保留，验证两种运行时|3|8–16|
|P2 动态拓扑|P1|支持 1→2→3+，迁移检查点、重入、回退和摘流，核对数据与仲裁，记录实际中断窗口|3|10–22|
|P3 应用弹性|P1，联调需 P2|Prometheus 指标、HPA/KEDA、单控制者、冷却和连接预算，验证增压扩容和降压收缩|2|5–12|
|P4 计算资源|P0，联调需 P2/P3|通用已有主机与首个云适配器（优先阿里云），幂等创建、加入、排空、释放及预算阻断。其他云逐家单估|3|10–22|
|P5 数据弹性|P2|备库建立、延迟隔离、追平回流、故障接管与旧主回归。验证无双写和备份可恢复|3|10–24|
|P6 吞吐|P3/P5|分布式缓存、合并失效、过载保护与连接预算。沿用 P4 商城场景，比较成功吞吐、各类 P95/P99、错误和库存核账|3|6–16|
|P7 管理体验|P2–P5|Manager 展示拓扑、指标、预算、扩缩容原因、失败恢复与审计，验证权限和单机兼容|2|5–12|
|P8 发布验收|P0–P7|升级回滚、断网断机、异地恢复、持续负载、成本与清理，区分模拟和实机证据，记录 RPO/RTO|3|8–20|

合计 64–149 agent 小时。P1 后可并行开发 P2/P3，P4 接口实现可从 P0 后开始。阶段依赖通过后才启用相应行为。预期吞吐以实测为准，百倍作为探索目标。基线见 [Docker P4 报告](2026-12-16-docker-p4.md)。

## P0 交付记录

2026-12-16 完成兼容接口接入。下一阶段 P1。以下接口只在进程内部选择，未新增对外运行时参数。

|实际路径|接入位置|保持的约束|
|---|---|---|
|节点列表和资源探测|[InventorySource](../../../apps/manager/internal/nodes/inventory.go)|默认读现有注册库，按节点代次使用 mTLS 探测。注册、凭据与写操作仍由原服务负责|
|单机生命周期|[projectRuntime](../../../apps/provisioner/internal/runtime/project_runtime.go)|默认 Compose，保留工作区锁、启动顺序、删除确认与项目身份校验。绑定失败直接返回|
|HA 应用执行与日志|[appRuntime](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/internal/nodeapi/ha_app.go)|保留 Agent 权限、工作区绑定、数据库检查、日志过滤和回执|
|HA 网关|[gatewayRuntime](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/internal/nodeapi/ha_gateway.go)|与应用在同一 Agent 入口选择，保留原始操作绑定、停止重试与回执|

回归命令如下。全仓 Go 测试通过，73 个包有测试，9 个包无测试。三个改动包的竞态检测通过。替身用于验证执行边界，未做实机部署验收。

```sh
go test ./...
go test -race ./internal/nodeapi ./apps/manager/internal/nodes ./apps/provisioner/internal/runtime
```

P1 还需处理安装、模板渲染、配置重建、Functions 发布和服务发现等 Compose 依赖。P0 未引入 K3s、修改现有副本策略、迁移数据或调用云资源 API。

## P1 交付记录

2026-12-16 · 已提供[可选 K3s 安装和应用发布入口](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/k3s.md)。支持单机初始化、工作与控制节点加入、离线包构建校验、PostgREST 和 Functions 内网服务、发布及显式回滚。Docker 内三控制节点和一工作节点 Ready，应用跨节点业务验证通过。Linux systemd 与完整官方离线发行包的实机验收待办。既有 Manager 与 Compose 仍按原流程运行。后续 P2 负责在线拓扑变更及存量迁移，P3 负责应用自动伸缩。

## P2 交付记录

2026-12-16 · [evolve 应用演进](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/k3s-evolution.md) 和 [migrate 数据迁移](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/k3s-migration.md) 均通过 install-supabase-node.sh k3s 显式启用。保留既有 Compose、HA 入口和默认安装行为。

- Docker Desktop arm64 上使用 K3s v1.35.2+k3s1，一台 server 加两台 agent。验证 P1 由单副本扩为每个应用节点各一份 REST 和 Functions，再撤销扩展。显式回退只恢复应用调度，保留新增主机。P2 后以相同副本数重新发布 P1 成功，拓扑仍一致。
- [实验摘要](2026-12-16-v2-p2-results.json) 中 first、second 为初轮计划最终状态。初轮 2→3 扩展的 343 组探测出现一次 REST 连接重置。开发期间检查点结构变更一度阻止回退，恢复原状态后逆序回到了单副本。最终版本要求同一操作使用同一版本工具。增加新 Pod 退出等待后，two、three 的 1→2→3→2 期间每隔约 200 ms 串行访问 ClusterIP 的 /items 和 /health，共 1,024 组全部通过。此采样未测持续写入和长连接，无法排除采样间隙的中断。
- injected 在真实 REST patch 后模拟 kubectl 首次 rollout status 命令失败，控制器自动恢复两副本，检查点为 reverted。单测另覆盖进程中断、恢复、资源漂移、并发锁、回执与交接后禁止回切。
- 在只提供测试读取的 PostgreSQL 17.6 上使用 TLS 和专用复制账号执行 migrate-ha-postgres.py to-cluster。pg_verifybackup 校验通过，另复制归档到隔离工作目录，仅通过 Unix socket 只读启动，系统标识与原记录 42 一致。真实 K3s 目标绑定检查单独通过。源库测试只读设置使新 REST 实例暂时未就绪，旧副本继续提供读取，恢复源库正常设置后继续扩展。
- 实际站点的入口摘流、源库停写、对象封存与目标写权限切换未串联实测。站点适配器、独立故障域和实机中断时长仍需验收。单机 Compose 搬库要安排停写，不能以本轮应用扩展的探测结果作为整站无停机承诺。

## P3 交付记录

2026-12-16 · 已交付 [Prometheus、HPA 与 KEDA 可选接入](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/k3s-autoscale.md)。KEDA 安装与应用策略分开，按 REST、Functions 的真实请求量独立调整副本。单服务单 HPA，加入监控采样完整性、缩容稳定期、P2 副本下限、连接预算及手工发布互斥。保留 Compose 和既有 Manager HA 控制路径。见[三节点实测与限制](2026-12-16-v2-p3-autoscale.md)。未接入云主机购买、数据库读副本增减或 Manager UI，这些分别属于 P4、P5 和 P7。

### P4 计算资源

2026-12-16 · [计算节点控制器](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/k3s-compute.md) 接入 P3 需求信号，支持预加入专用节点的暂停与恢复、逐个排空、持久化续做和可选 [ECS 生命周期](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/k3s-ecs.md)。默认关闭。阿里云购买、私网 SSH 加入与释放仅做模拟测试，尚未在真实云环境联验。

[Docker Desktop 两轮采样](2026-12-16-v2-p4-results.json)使用三台共享宿主机的 K3s 节点、8 个商品查询客户端，每轮 115 秒。REST CPU 请求设为 5500m，以产生真实调度不足，控制器采样间隔和冷却均为 5 秒，扩缩各需一次有效信号。两轮可调度节点和 REST 就绪副本均为 1 → 3 → 1。首轮两次 Pod 标注失败后自动重试成功。改为只标注 Ready Pod 后，复测第 36 秒看到三个就绪副本，第 160 秒回到一个。复测脚本在两节点均已暂停时结束，最后一次排空完成记录尚未写入，随后用同一账本执行 tick 完成确认，再次 tick 保持单节点。两轮分别为 6029、6481 请求/秒，P95 为 2.421、2.198 毫秒，均无请求错误。仅验证读流量驱动的调度闭环，不用于推断物理扩容收益。P5 继续处理数据库副本弹性。

### P5 数据弹性

2026-12-16 · [三节点控制入口与限制](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/k3s-database.md)及[本地实测记录](2026-12-16-v2-p5-docker.log)。隔离网络内 PostgreSQL 16 与 HAProxy 3.0，2 个读连接触发第二台备库创建。演练阈值 1024 字节，C 回放落后 2,210,752 字节时被摘流，追平回流。再暂停回放并恢复，验证第二次摘流和原地址复用。A 强停后按 tick 接管到 B，旧主重建为备库。将 10,003 笔订单逻辑备份恢复至独立数据库。再由常驻 run 以 2 秒间隔、连续 2 次失败策略自动切换 B 到 C，从发起强停到经代理成功写入为 8.43 秒。最终三台均为 10,005 笔订单、总额 1,000,500，恢复库保有 10,003 笔，角色为一主两备。本轮只验证单 Docker 管理域与同步提交，跨主机生产仲裁仍沿用既有方案。未切换现有用户数据库。

### P6 吞吐

2026-12-16 · 在原有 HA 读缓存代理上增加可选的[商城 P6 模式](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-read-cache.md)，覆盖公共商品 Redis 租约、请求合并、订单失效、积压时的独立读事务流水线与受限写入预算。原配置默认不启用。详见[三节点商城实测与范围](2026-12-16-v2-p6.md)。

P6 追加[单主写入优化和四轮复测](2026-12-16-v2-p6-writer.md)。在非分区商城实验库按语句合并新订单失效事件，默认关闭。

- [P6 同步复制等待与 WAL 优化、三轮商城对照和一致性验证](2026-12-16-v2-p6-wal.md)

- [P6 双主分片、独立同步复制及三节点对照](2026-12-16-v2-p6-shards.md)

- [P6 双分片 P0 三组性能、故障与核账对照](2026-12-16-v2-p6-shard-p0.md)

## P7 管理体验

P6 单宿主机对照已记录，保持分片优化默认关闭。物理扩展收益、跨机网络和持续负载转入 P8 独立验收，不作为 P7 的前置条件。

已接入[只读弹性容量面板](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/k3s-dashboard.md)，按一个 K3s 应用展示节点、业务请求速率、目标与就绪副本、连接与计算预算、调度信号及原因、数据库恢复阶段和控制器事件。单机默认关闭。采集器和 Manager 之间只交换脱敏快照。已做本地组件与权限回归，真实集群端到端、发布升级与回滚、故障恢复和成本验收留在 P8。

### P8 本地发布验收记录

[发布流程与实机清单](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/p8-release.md) · [本地证据索引](p8-release.json)

本地分项覆盖 Manager 升级回退和重升、应用坏版本受控回退、P7 真实采样与 Manager 权限、主库隔离与退出、加密备份及 WAL 恢复、持续读写和模拟预算。两分钟数据库负载完成 11,884 写和 23,738 读，失败 0，21 次同步检查通过，三库各核对 11,885 行（含初始记录）。故障接管样本已确认订单损失 0。备份恢复两次均保留导出内 1,000 单，导出后新增的 1 单不在恢复范围。多机性能、独立故障域、真实异地恢复与云账单清理仍待实机验收。

[控制面跨版本补测](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/p8-control.md)已在同一 Docker 主机上完成 1.34.5 → 1.35.2 → 1.34.5。SQLite 单节点冷备回退、三控制节点 etcd 逐台升级和全停快照重建均通过，已加入发布检查。首次 SQLite 回滚版本查询退出 137，后续两次复现定位到启动探针与 cgroup v2 控制器启用之间的竞争。调整探针顺序并验证新租约后，[五轮独立 SQLite 演练](p8-control-stability.json)全部通过。阶段耗时参见[报告](p8-control.json)，不代表业务停机时长。
