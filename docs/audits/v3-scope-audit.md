# V3 范围审计 · 哪些功能超出了原规划

2026-12-29 · `bgsgs/analytics-040` · `c3101f8a` 加本地未提交与未跟踪文件

## 2026-12-30 入口复核

本轮以 `ef43442` 为准。原生三席仅留已有安装的兼容逻辑与共用依赖。工作树中的旧读缓存、旧区域恢复、分片实验、旧任务安装器和专用测试脚本已从主线移出。V2 的 `k3s migrate` 和独立 `workloads` 命令退出，K3s 帮助按实际交付文件列出入口。V3 迁移和演进仍在 `k3s v3` 下。历史手册仅作记录。

本机恢复点不再导入区域站点脚本。项目 Worker 仍调用 `scripts/migrate-ha-postgres.py --online-backup`，发行清单保留该在线备份能力，已去掉离线迁移分支。节点、旧项目登记、共用字段、原有数据库迁移和兼容项目的备份入口保留。下文为历史审计记录。

## 收敛后的工作区

| 范围 | 当前行为 |
|---|---|
| V3 主线 | 共享节点能力由 `clusterEdition` 标识。K3s 项目、SSH、节点、弹性指标和单机备份独立于原生 HA 预检。前端兼容旧 Manager 的会话格式。 |
| 原生三席管理 | [启动判定](../../apps/manager/cmd/manager/native_ha.go)只在集群版生效。新环境默认不挂载原生 HA 预检、预留、分配、三席服务器和区域登记路由，也不启动对应后台任务。已有记录或原生专用设置自动保留兼容入口。显式开启方式见[兼容手册](../operations/native-ha-compat.md)。 |
| 旧缓存和区域恢复 | 专用命令、旧项目接口和兼容测试保留。旧缓存安装脚本和区域恢复脚本退出默认 Docker 构建上下文。原生读缓存镜像仍有独立构建文件。 |
| 实验与共用模块 | 分片实验迁入 [experiments/commerce-shard](../../experiments/commerce-shard)，原 shell 命令继续转发。私有 Worker 目录不进入默认 Docker 上下文。标准部署包和升级包从同一份 `deploy/local-workers/settings.py` 提取共用模块，交付为 `scripts/k3s/v3_fields.py`。 |

本次采用入口和运行时隔离。Manager 仍包含旧项目所需的兼容代码和数据库迁移。未删除用户项目、旧账本或既有 CLI，未启用收费资源。

**启动隔离复验**　[配置入口](../../apps/manager/cmd/manager/native_ha.go)先判断是否需要原生兼容，再校验该模式的扩缩策略。修复前，空库设置 `SBI_NATIVE_HA=0` 与 `HA_AUTOSCALE_REST_RPS=invalid` 会退出 1。修复后用相同参数重启临时 Manager，登录后节点接口返回 200，旧预检、预留和恢复接口均返回 404。显式开启和仅有旧恢复记录两组均返回四个 200，单机版均为 404。原生专用开关及历史账本的兼容语义见[手册](../operations/native-ha-compat.md)。

### 2026-12-29 再核对

四项均保留源码。重建当前 Manager，以临时管理库登录，新集群节点接口 200，原生预检、预留和恢复登记均 404。显式启用原生 HA 或仅有旧恢复记录时四项均 200，单机均 404。前端原生项目和旧恢复直达页也检查 `haPreflight`。标准安装器 `release_files()` 展开的 182 个文件中未发现旧缓存、旧区域工具或分片实验的独立文件。原生 HA 兼容代码仍编入 Manager，旧缓存可单独构建，区域工具仍可单独打包，分片实验保留旧命令转发。结论限于默认 V3 入口和交付范围。

### 本地复验

- 新构建的 Manager 使用临时管理库、管理员登录及回环 HTTP 复核。新集群节点接口返回 200，原生 HA 预检、预留、恢复登记返回 404。显式启用及仅有旧恢复记录时四个接口均为 200。单机四个接口均为 404。
- Manager、HTTP API、节点、存储、HA 预检及原生缓存 Go 测试通过。前端 86 个文件 753 项通过，调整入口文案后另跑相关 89 项和类型检查。V3、KEDA、连接池与恢复等 340 项回归通过。
- 两个安装器模拟测试、11 个 V3 命令入口、4 项分发测试、Linux 容器内 23 项布局和升级测试通过。旧区域恢复 50 项、Worker 配置 9 项及读缓存安装器测试通过。区域恢复中需要指定二进制的用例另用新编译 Manager 补跑。
- 隔离测试库使用历史单机与集群 Manager，分别完成 064 → 068 → 064 → 068、登录、锁和身份校验。标准安装器实际解包后加载了共用配置、V3 和起步版模块。独立临时源码快照 `907801e8e832` 构建 Linux ARM64 升级包并复核 224 个文件。快照仅供本地验证。未重新执行多机部署或现有生产项目升级。

## 收敛前的审计记录

**最明确的范围扩大出现在恢复阶段。** 当时要求按 V3 恢复功能，实际操作接近整笔撤销 main 的移除提交。旧的原生 HA 管理、专用缓存和实验工具随之回到工作区。部分入口面向用户，部分只用于开发。没有发现本轮新写、缺少需求依据又随 V3 默认启用的独立产品功能。

本报告把“跑偏”限定为超出授权范围的功能扩张。实现遗漏、阈值错误、性能下降和缺少验收分别见[实现及验收差距](v3-gap-audit.md)。Git 可以证明文件来源、变更范围和部分调用关系，无法单独证明历史功能最初由谁提出或是否曾获得口头授权。

## 如何判断

以删除前 `ee402c47:docs/supabase-v3.md`、[V3 原始规划](../superpowers/plans/2026-12-17-v3-elastic.md)及明确追加的性能优化、业务指标扩缩、独立 KEDA 和旧 Compose 升级要求为准。对照[工作区总纲](../supabase-v3.md)识别后补内容。专项手册可以说明功能来源和使用方式，不能单凭一份与实现一同出现的手册认定功能属于 V3。

比较删除前 `ee402c47`、移除提交 `ef5f3de5`、合并后的 `c3101f8a`、合并前暂存快照 `57e3d83d` 及其未跟踪文件父树、`origin/main` 当时指向的 `5d0ad34f` 和当前磁盘内容。只读比较文件路径与内容，未应用暂存、检出旧版或修改索引。

| 对比项 | 结果 |
|---|---|
| 移除提交的路径集合 | 关闭重命名识别后共 1,683 条路径。重命名的源、目标分开计数，不能与历史记录的 1,515 个删除文件直接比较。 |
| 其中 1,643 条回到删除前状态 | 1,621 个文件内容完全一致，另 22 条路径在旧树和当前均不存在，包含安装器文件移回原目录等情况。 |
| 其余 40 条 | 39 条在恢复后还包含其他修改，1 条保留合并版本，为 `apps/provisioner/internal/server/server_test.go`。 |

这些数字说明恢复覆盖范围，无法据此推算多余代码比例。合并后的大批未跟踪文件主要是历史代码。

## 1. 建议从 V3 主线划出的恢复内容

| 优先级与内容 | 来源、实际入口和影响 | 范围判断与建议 |
|---|---|---|
| 高 · 原生三席 HA 管理和 Patroni 链路 | [原生 HA 专项计划](../superpowers/plans/2026-12-13-ha-parallel-delivery.md)早于 V3。[节点安装器](../../scripts/install-supabase-node.sh#L38)恢复 Patroni、etcd、三席授权、旧主切换等参数。[Manager 路由](../../apps/manager/internal/httpapi/router.go#L130)在配置节点服务时挂载 [HA 预检与预留](../../apps/manager/internal/httpapi/ha_preflight.go#L16)。旧管理能力已进入共享产品入口。 | 这是最值得收窄的一项。V3 P1 选定 K3s 控制器，[A/B/W 起步版](../operations/manager-starter-ha.md)同样从 K3s single 演进。原生三席部署单独归类、控制入口和测试范围。保留共用的节点、权限、账本及兼容能力。未发现 V3 默认启动第二套选主。 |
| 中 · 原生 HA 公共表读缓存 | [独立安装命令](../../scripts/install-ha-read-cache.sh)、[缓存实现](../../internal/hareadcache)、[触发器 SQL](../../scripts/ha-lab/cache-watch.sql)和[使用限制](../operations/ha-read-cache.md)。旧缓存使用单独的代理和失效队列，默认关闭。 | V3 P2 的目标是异步 PostgreSQL 只读副本与路由。原生缓存有自己的维护成本，单独归入旧 HA。不能用它的命中率证明副本分流有收益。 |
| 中 · 旧区域恢复工具 | [ha-region.py](../../scripts/ha-region.py)及[旧恢复手册](../operations/ha-region.md)面向特定本地恢复点，另有三席集群专项。使用独立命令。 | 异地恢复本身属于 V3。恢复整套旧工具超出证明 V3 可恢复所需的范围。保留可复用的材料校验，旧拓扑的演练不计入 V3 异地接流。 |
| 低 · 跨数据库商城分片 | [历史实验](../../scripts/ha-lab/commerce-shard-lab.sh)由 `c2e034fe` 引入，含独立路由、工作库 SQL 和压测程序，共 6 个同前缀文件。[V3 规划第 25 行](../superpowers/plans/2026-12-17-v3-elastic.md#L25)明确分片另行评估。 | 独立实验，未见接入 V3 安装。保留为研究资料即可。V3 P5 使用单写主和读副本的同数据集对照。 |
| 低 · 针对固定本机环境的 Docker Worker 工具 | [本地实验说明](../../deploy/local-workers/README.md)依赖特定私有目录、历史编排文件及卷。31 个目录内文件与删除前一致。 | 实验环境生命周期、控制器和本机升级不纳入 V3 产品功能。该目录存在真实共用依赖，[v3_manager_settings.py](../../scripts/k3s/v3_manager_settings.py#L19)会读取 `settings.py`，不可整目录删除。 |

上表列出五组范围外或可独立管理的历史实现。其中原生 HA 管理影响产品入口，后两组主要增加仓库维护量。没有证据表明这些历史功能都是 Agent 临时编写。

## 2. 另有依据的可选能力

- [标准三节点 Redis 缓存](../operations/standard-elastic-ha-cache.md)与上表的原生 HA 缓存是两条路径。原始规划允许按需引入 Redis。标准安装器携带模块，仍需特定 Mixed 拓扑与显式表配置。单独验收，无需加入 P2 默认流程。
- [阿里云自动部署](../operations/aliyun-automatic.md)覆盖账号资源编排，范围比 V3 的 ESS 容量接入更广。[计算池加速和预热](../operations/k3s-ess.md#L166)有专门开关。V3 总纲并未要求自动开通云资源。本轮没有调用云服务。
- [标准安装器源码清单](../../scripts/k3s/standard_airgap/installer.py#L13)实际展开 181 条路径，包含 `aliyun_auto.py`、`standard_redis.py`、`standard_cache.py`、`deploy/local-workers/settings.py`。未包含上述分片脚本、旧区域恢复脚本或新加的 8 个测试与实验文件。这里检查的是 Python 安装器源码清单，不能据此断言编译后的 Manager 没有其他入口。

## 3. 哪些改动不应归因于本轮 Agent 发散

| 变化 | 判断依据 |
|---|---|
| Functions 批量 ZIP、Dokploy 游戏部署文档 | `BatchDeploy.tsx`、`functionDeployment.ts` 和 `docs/operations/dokploy-bgsgs.md` 与合并前 `57e3d83d^3` 内容完全一致。它们不属于 V3，同时是已有本地工作。 |
| 社交登录头像、昵称和渠道资料 | `internal/social/profile.go`、`taobao.go`、用户页面等与 `5d0ad34f` 一致，属于另一条提交。BGSGS 040 选择也可追溯至原分支 `74b91aab`。 |
| 读代理的在途请求调度、连接复用、批量巡检 | 对应明确提出的分流性能优化。[代理](../../scripts/k3s/v3_route.py#L40)仍在已准入副本中选择。是否提速按性能数据另判。 |
| 业务压力 HPA、独立 KEDA、历史 Compose 升级 | 用户明确追加要求。和删除前树比较，新增的 V3 相关代码文件为 `keda_pressure.py`、`lab_meter.py`、`v3_compare.py`、`v3_hpa_smoke.py`、`v3_pool_traffic.py`、`test_demand_smoke.py`、`test_keda_pressure.py`、`tests/test_v3_entrypoints.py`，均用于验收或测试。已有文件中的产品代码也有修改。 |
| 同名写主更换 PostgreSQL 构建后自动新建全备 | 删除前总纲只写 24 小时或换主。旧版 `v3_recovery.py` 第 318–319 行已拒绝跨构建续归档，旧循环会反复选择不兼容基线。[现有轮换](../../scripts/k3s/v3_recovery.py#L346)补足归档连续性。属于合理的实现补充，确实增加了一次可能提前发生的全备，应核对磁盘预算。 |
| ESS 应用 CPU 条件、缺样时允许撤销 HPA | 均涉及已有功能的规则一致性。归入[实现差距](v3-gap-audit.md)，不计入新增功能。 |

## 4. 收敛建议

先按三个范围管理交付。V3 主线保留 single、起步版、ha、elastic、Compose 兼容及其必要依赖。原生三席 HA、旧缓存和旧区域工具单列兼容范围。分片与本机私有环境脚本留在实验范围。优先验证 Manager 和节点安装器能否分别隐藏原生 HA 专用入口而不影响 K3s 起步版、既有项目和单机升级。拆分前检查共享调用和离线包，避免按文件名前缀删除。

以上为收敛前的只读审计。后续实施结果见本文开头。
