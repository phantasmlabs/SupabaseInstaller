# V3 恢复后功能状态审计

> [V3 范围审计](v3-scope-audit.md)按历史来源核对超出原规划的恢复内容，区分产品入口、独立工具及合并前已有的本地工作。

> 最新结论见 [V3 实现差距与验收清单](v3-gap-audit.md)和[持续交易、独立恢复与分流对照](v3-continuity-recovery-performance.md)。下文按原 21 组保留阶段性统计。独立 KEDA 联动主动 ESS、停用 HPA 时的缺样处理、故障中持续交易核账和异地接流需按新清单单独判断。

本次核对 bgsgs/analytics-040 工作区，包含 c3101f8a 之后所有磁盘上的恢复文件和本地改动。仅检出该提交不能复现本报告。以 [V3 最终方案](../supabase-v3.md) 为准，结合 [P0–P5 规划](../superpowers/plans/2026-12-17-v3-elastic.md)、[操作手册](../operations/k3s-v3.md) 和各专项。范围为日常部署、业务流量、计划变更、扩缩容和恢复。排除断电、整网中断等极端工况。未操作生产环境或付费资源。

## 2026-12-29 常规场景复验

以下为该轮结论，后文保留最初 21 项的定义和历史快照。详见[本地验收记录](v3-local-acceptance.md)、[六档原始指标](v3-commerce-local.json)、[业务弹性和合成库复验](v3-performance-scaling-upgrade.md)及[同拓扑对照、独立 KEDA 与运行项目升级](v3-control-keda-compose.md)。按原口径区分本地功能与必须在目标环境取得的证据。

| 状态 | 项数 | 编号及边界 |
|---|---:|---|
| 已实现并有本地证据 | 17 | I1–I7、D1、D2、A1 运行中的旧 Compose 项目升级与 K3s 新装、A3 混合连接池、A4 默认双读节点、A5 计划迁移回切、A7 独立 KEDA 及项目 HPA、A9 同集群联合恢复、G1 商城分流对照、G2 分档计量与成本计算工具 |
| 已实现待补验 | 3 | A2 起步版与正式多机拓扑、A6 真机 SSH/systemd 演进、A8 云资源生命周期（本轮排除付费资源） |
| 未补齐 | 1 | G3 独立异地重建与业务接流的完整证据。已有本机隔离恢复结果 |
| 开发中、已知偏差 | 0 | 仅限本表已列条目。没有用短时压测替代生产容量判断 |

A1 已通过 K3s 重装、PITR、历史镜像合成库测试，以及在 0c7a97f4 上由 API 创建的运行项目 064 → 068 → 064 → 068 实验。原业务容器未替换，三次切换抽查 90 次读取成功，升级前后两个物理备份均完成隔离演练。A7 已验证 CPU HPA、项目业务压力 HPA 和独立 KEDA 的扩缩、实际接流与撤销。A2 已通过起步版组网与联合恢复，A6 已完成本地端到端。G2 只有 30 秒档位和成本计算逻辑，缺实价、长时稳态及异机报告。A4、A5 的结果限于本地拓扑。双读节点对照的吞吐量低于主路径，维持默认读白名单为空。未将断电或整网故障计入缺口。

## 上轮修复后复核

以下更新优先于下方历史统计。按原 21 项拆分，已实现 9 项，开发中 2 项，未补齐 1 项，待验收 9 项，已知偏差剩余 0 项。规则验证不代表线上验收。

- D1、D2 转为已实现。v3_recovery.cycle 在构建变更时验证主库身份后重建基线，未知构建仍拒绝。capacity.project_observe 将业务压力与主动购机分开。真实升级后的归档、付费环境均待实测。
- G1、G2 转为开发中。[商城对照入口](../../scripts/k3s/v3_compare.py)已接入分流、等量回放及指标计算。Node 模拟请求核对 624 和 1248 笔订单，未取得真实吞吐或成本结论。
- G3 保留未补齐。A 类维持待验收。Docker 实测通过 PgBouncer、单节点 Auth、登录提供商、Storage、Realtime 及迁移提交前回滚。第二次迁移期间宿主环境中断，未确认提交后恢复、读副本扩缩和最终订单核账。
- 本地回归覆盖 test_v3_capacity、test_v3_recovery、test_compute_project_hpa、test_project_scaling 共 61 项，另有 ProjectScaling 前端 6 项及 PgBouncer 2 项。

## 修复前结论

把可独立验证的规则、端到端场景和验收工具分开统计。共 21 项，不能按项数计算产品完成率。

| 分类 | 项数 | 依据 |
|---|---:|---|
| 正在开发 | 0 项可确认 | 未找到明确标注进行中的 V3 任务。没有团队工单或人员分配证据，未提交状态本身不说明进度 |
| 已实现 | 7 | 入口与执行逻辑存在，规则已有对应本地验证 |
| 未实现或未补齐 | 3 | 缺少 V3 验收所需的完整工具或交付结果，已有部分可复用组件 |
| 已实现待验收 | 9 | 有执行路径，但尚缺指定拓扑或真实业务证据 |
| 跑偏或衔接有缺口 | 2 | 一项可复现的运行问题，一项文档与执行条件差异 |

## 一、已实现

以下源码路径默认位于 scripts/k3s。这里只确认表内规则，不推断生产容量。

| 编号 | 对照项 | 代码与验证 |
|---|---|---|
| I1 | §1、P4 三种部署配置及命令分派 | v3_profile.py:36–107 将 single、ha、elastic 转成参数，校验两台同步候选和 1–5 台读节点，禁止重复节点。test_v3_profile.py 覆盖三份样例，tests/test_v3_entrypoints.py 覆盖 11 个命令入口 |
| I2 | §2、P0 池和连接预算 | v3.py:181、224，v3_pool.py:7–31、102–115，project_scaling.py:181、293。数据库 100，客户端 256，后端 REST 16、Auth 8、Storage 8，另计直连和维护预留。真实复用单独待验 |
| I3 | §2、P1 同步写入及角色约束 | v3_sync.py:68–112、core_failover.py:123–136、637–641。校验同步设置、复制候选和写入屏障。test_v3_failover.py 校验候选与任期 |
| I4 | §2–3、P2 表级读分流 | v3_route.py:40–55、165–230，v3_reads.py:20–35、207–215。专用入口仅接收单层资源 GET/HEAD，未声明资源回主，响应标注来源。空白名单暂停扩缩，符合文档 |
| I5 | §3、P2 读副本策略 | v3_reads.py:137–158、207–295。100/20 RPS，2/5 次采样，冷却 60 秒，1 MiB WAL 差距。计数重置、过期采样、回流与排空有测试 |
| I6 | §3 HPA 预览与提交保护 | project_scaling.py:334 起，capacity.py:226–310。校验部署归属、预览凭据、就绪副本和 60 秒内的指标，REST 与 Functions 有各自策略。默认关闭 |
| I7 | §3、P5 物理备份及 PITR 基本约束 | v3_recovery.py:290–343、372–377，v3_restore.py。默认 300 秒归档循环、24 小时全备周期，按目标窗口检查 WAL，生成隔离只读副本。镜像升级衔接见 D1 |

## 二、已实现，等待验收

| 编号 | 功能与证据 | 尚需取得的结果 |
|---|---|---|
| A1 | Compose 兼容、V3 single 安装。install-supabase-manager.sh、v3.py:256 起 | 分别完成旧单机升级和 K3s 新装，验证登录、下单、文件、Realtime、备份及重复执行 |
| A2 | 起步版 A/B/W 与三数据节点 HA。starter_controller.py、v3_sync.py、core_failover.py | 在两种拓扑分别核对正常复制、唯一写入口、计划切换后读写及客户端重连。见证节点不算数据副本 |
| A3 | P0 实际连接与监控。v3_pool.py、v3_metrics.py | 真实 Auth、Storage、REST 并发下验证连接复用、上限、等待和 Prometheus 数据。此次 Docker 复用测试跳过 |
| A4 | P2 默认策略读扩缩。v3_read_smoke.py、v3_smoke.py:208 | 既有低阈值演练是 3/1 RPS、3 次缩容采样、64 KiB 延迟。需以正式默认值验证多读节点扩缩、路由比例、回主、追平及缩零 |
| A5 | P3 计划升配、迁移与反向切换。v3_move.py、v3_resize.py、v3_audit.py、v3_move_smoke.py | 按目标数据量验证冻结时长、表摘要、新增订单和反向同步。已有本地小规模记录 |
| A6 | P4 single → ha / elastic。v3_evolve.py:145–273、v3_relocate.py | 真机 SSH、systemd 环境验证原凭据和域名、两备同步、可取消边界、提交后续跑及应用连续性 |
| A7 | REST/Functions HPA、KEDA 与业务指标。project_scaling.py、keda.py、apps/metrics-adapter | v3_read_smoke.py:98–105 只要求两个 HPA 取得 CPU 数据。需观察实际副本增长、业务流量分布、缩容和策略撤销，分开验证 KEDA |
| A8 | ESS 容量策略、预算、回收。capacity.py:315–345、compute.py:651–729、ess_budget.py | 真实授权环境逐项核对购买、节点入群、接流、排空、释放与实际账单。预算模型只提供估算 |
| A9 | 联合恢复点、控制面备份、隔离演练。v3_manager_backup.py、v3_joint.py、v3_joint_drill.py、v3_control.py | 按修正后的流程完整重跑一次，核对数据库、对象版本、已激活函数、Manager 与业务摘要，留存 RPO/RTO。[历史记录](../operations/v3-joint-recovery.md)说明部分步骤分段完成 |

## 三、未补齐的验收能力

| 编号 | 规划要求 | 已有和缺少的部分 |
|---|---|---|
| G1 | §5 第 2 步，同一数据集比较主路径与读分流 | v3_capacity.py:56–94、126–131 的商城请求全部发向 shop-rest。v3_read_smoke.py:20–32 单独建立 catalog_items。未找到复用同一份商品、订单、JWT 与流量序列的对照入口。需仅把允许延迟的商品查询切到 shop-read，并统计实际来源 |
| G2 | §5 统一负载的稳态压测与完整成本报告 | v3_capacity.py:92、112–123 固定 12/48/96 并发、每客户端 20 次、624 笔新增订单。已有 P95/P99 和库存核账。shop_sustain.py 可持续压测，ess_budget.py 可估算成本，未找到把两者接入这套 V3 数据并在同一测量窗口汇总池等待、WAL、资源和单位成本的报告。历史短测最长 1.23 秒 |
| G3 | §5 第 6 步，异地业务恢复的完整交付证据 | [联合演练](../operations/v3-joint-drill.md)依赖源集群，[控制面恢复](../operations/v3-control-recovery.md)验证控制面材料，[Docker 演练](../operations/v3-docker-drill.md)验证独立数据副本。未找到以异地目标独立完成身份、对象、应用读写和入口验证的同一份 V3 记录。可人工联测，文档没有要求一键自动切流 |

以上属于验收工具或成果缺口，没有证据证明某个 P0–P4 核心模块整项只写了文档。

## 四、偏差及优先级

**D1 · 高 · 同名主库更换 PostgreSQL 构建后，归档可能暂停。** project_services.py:591、735 会先做升级前备份再登记新构建。v3_recovery.py:346–358 只按写主名、jwtBinding 和时间选候选，未先比对构建。seal 在 315–320 行正确拒绝混用不同构建，watch 在 418–426 行等待下轮。旧基线仍在周期内时会反复被选中。影响是最近可恢复时间可能停止推进。未观察到历史备份损坏。

复现使用临时目录和真实目录读写逻辑，模拟数据库时钟、源端与新全备执行。旧基线 1 小时，周期 24 小时，shop-pg 从 17.6.1.136 变为 17.6.1.156。cycle 返回 `create a new base after changing the PostgreSQL build`，未调用 create。更换为 shop-pg-b、shop-pg-g1-c 时均选择新基线。core_failover.py:439–450、760–762 为回归节点建立新实例名，未复现普通 A→B→A 回切误用旧基线。建议只对已核验的构建变化主动建立新基线，继续拒绝身份冲突、缺段或篡改。当前运维可在升级窗口显式创建新全备并核验归档推进。

**D2 · 中 · ESS 主动扩容条件与总纲表述不一致。** 总纲 §3 写明应用到上限且 CPU 持续过高。capacity.py:331–342 另允许综合压力和业务指标超标作为触发信号，仍需节点 CPU ≥75% 或内存 ≥80%，并经过后续预算与采购控制。[专项文档](../operations/cluster-observability.md)已允许业务指标参与 HPA，但两者对付费扩容的说明不一致。建议保留默认 CPU 路径，明确业务指标是否获准触发购机并在预览中展示触发原因。未发现绕过预算或无授权采购的证据。

## 五、复验范围

本轮重新运行 scripts/k3s 下 test_v3*.py 及 test_compute_project_hpa、test_compute_ess_control、test_project_scaling、test_capacity、test_starter_controller、v3_manager_backup_test、v3_studio_test，使用恢复后构建的 Manager。307 项中 306 通过，test_v3_pool.Pool.test_docker_reuse 跳过。其他前端与 Go 历史验证见[恢复记录](v3-restoration.md)。本轮为审计，未修改运行逻辑。

建议优先复核 D1，再确定 D2 的计费口径，补 G1/G2 后进行 A4、A7、A8。A1–A3、A5、A6 和 A9 可按各自前提独立验证。Compose 直接演进、自动购买主库规格、缩零后自动退还云主机和默认开启读分流均不属于总纲承诺。
