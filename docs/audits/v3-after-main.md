# V3 合并后功能审计

> 历史快照。本文描述 c3101f8a 合并时的状态。后续工作区已恢复 V3，见[恢复记录与复验范围](v3-restoration.md)。

审计对象为 bgsgs/analytics-040 的本地合并提交 `c3101f8a` 和恢复的本地改动。父提交为 `74b91aab` 和 `ef5f3de5`。对照 [V3 最终方案](../supabase-v3.md)、[P0–P5 规划](../superpowers/plans/2026-12-17-v3-elastic.md)、[操作手册](../operations/k3s-v3.md)及关联专项。只审计日常部署、运行、扩缩、变更与恢复。极端故障场景不纳入缺口或验收。

**版本结论**　main 的最后一次提交明确移除了 K3s 与原生 HA 管理。合并提交与 main 仅相差 shared-bgsgs.md 中的 040 文档选择。合并前两份工作区报告仅供历史参考。对照删除前的 ee402c47，9 份文档明确写出的 23 个脚本及服务路径当时全部存在，当前 22 个删除，余下的安装脚本拒绝 V3 命令。由此不能把整个 V3 称为从未开发，也不能沿用旧测试报告签收新版。

## 1. 当前仅有规划或示例，缺少可执行交付

| V3 条款 | 执行链核查 | 判定 |
|---|---|---|
| §1、P4 single / ha / elastic | docs/examples 保留三份 JSON，v3_profile.py、v3.py、v3_evolve.py 和 Manager 集群创建接口删除 | 三套配置均不能安装。普通 Compose 无法充当 evolve 的源项目 |
| §1 起步版 A/B/W | ha_create.go、ha_servers.go、ha_switch.go 等已删除。安装器检测到旧 HA 配置会拒绝更新 | 无新建、管理、计划切换链路 |
| §2、P0 服务拆分 | v3_apps.py、v3_pool.py、v3_metrics.py 删除 | 无独立应用节点部署、PgBouncer 256 客户端和 16/8/8 后端额度、V3 Prometheus 链路 |
| §2、P1 数据库 | v3_sync.py、v3-ha 服务及主管理入口删除 | 无三节点同步配置、单控制器账本、计划换主及原入口连接刷新 |
| §2、P2 读分流 | v3_route.py、v3_reads.py 删除。生产代码未找到 eventualTables 或 X-SBI-Read-Source | 无按表授权读路由、主库回落、延迟撤流与追平回流。示例空列表按旧设计也不会自动分流 |
| §3、P2 读扩缩 | 没有读采样执行器及管理循环 | 连续 2 次 100 RPS、5 次 20 RPS、60 秒冷却、1 MiB 阈值均无当前执行路径 |
| §3 应用弹性 | compute.go、ha_scale.go、metrics-adapter、V3 容量模块和 ESS 控制链删除 | 无 REST/Functions 双 HPA、60 秒采样、KEDA 互斥、连接预算检查、自动入群与排空 |
| §3、P3 主库变更 | v3_move.py 和迁移演练脚本删除 | 无候选升配、冻结、核账、反向同步切换。自动购机或升配 ECS 本来就不属于 P3 |
| §3、P4 在线演进 | 缺少 preview、evolve、resume 执行器和状态账本 | 无保留项目身份的在线演进、中断续跑和取消 |
| §3、P5 备份 | V3 定时器、v3_backup、v3_restore、v3_joint、Manager 备份桥均删除 | 无随换主更新的备份链、集群临时只读 PITR、S3/Edge/Manager 联合恢复点 |
| §5 正常业务容量 | 原商城 V3 工具及读压测脚本删除，保留单机容量脚本 | 无法按旧 V3 拓扑复跑 1,000 用户、5 万商品、10 万订单及 12/48/96 并发。旧短测不代表新版容量 |

以上大项有历史实现痕迹。没有充分证据将其中某项判为从立项起始终只有文档。旧版另需独立控制面、共享 S3 和 ESS 授权，原方案也没有承诺把 Compose 自动转换为 K3s 或随读副本缩零自动释放云主机。

## 2. 保留一部分或行为已改变

| 优先级 | 现象与定位 | 影响和处理建议 |
|---|---|---|
| 高 | [安装说明](../operations/install.md) 限定独立 Docker，V3 主页及手册仍以当前可用口吻发布 | 在历史手册标注最后适用版本。已有 K3s 项目不要套用当前安装器。scripts/install-supabase-manager.sh 第 351 行已有拒绝逻辑 |
| 高 | apps/web/src/features/ha/runtimeConfiguration.ts 第 7–11 行仍为 ha.k3s- 项目请求 /api/projects/{id}/runtime-settings。AuthenticationWorkspace 和 FunctionSecretsPage 引用此函数。Manager 未注册该路径 | 旧 ID 若进入这条分支会请求无对应处理器的接口。建议显示历史部署提示或限制入口。未证明普通项目受影响 |
| 中 | scripts/install-supabase-manager.sh 第 29、177 行仍使用 cluster 参数。httpapi/router.go 第 42–78 行保留 elastic 社交登录及 HA Auth 路由 | 管理的单位是独立 Docker 主机。保留登录桥和节点登记不代表集群编排。scripts/k3s/compute.py 自述为登录兼容辅助 |
| 中 | 单机使用 Supavisor，见 render/services.go 和 render/render.go。服务参数及主机端口可配 | 不具备 V3 PgBouncer 的角色预算或自动扩容前校验。不能复用同一验收表 |
| 中 | httpapi/backups.go 有恢复副本。dbbackup/wal.go 支持 WAL，point.go 支持本地文件恢复点 | [按目标回放](../operations/wal-recovery.md)和[本地联合采集](../operations/local-recovery-points.md)是不同流程。本地文件恢复点不能直接按时间回放，不覆盖远端 S3 的 V3 联合恢复 |
| 中 | docs/operations/shared-bgsgs.md 指向 040，scripts/k3s/system_database.py 按合并决定删除 | 保留人工操作资料，不能据此认定自动调度或迁移生效。需检查单机交付包或外部制品 |

## 3. 有实现，可进入常规验收

下列结论限当前保留路径。“待验”表示本次没有取得相应真实环境的端到端证据。V3 专属集群功能没有一项适合直接排入当前版本验收。

| 场景 | 实现证据 | 通过标准 |
|---|---|---|
| Compose 新建、存量升级 | Manager projects.go、configuration.go，Provisioner officialtemplate/release.go 和 runtime | 在受支持的模板上新建两个项目，升级一个，核对域名、凭据、表记录、函数、自定义文件和另一项目状态。重复执行不产生重复资源 |
| 多主机独立管理 | nodes.go、deployment/route.go、nodeagent | 两台已登记 Agent 分别创建、启停、更新项目，核对端口、操作回执与仓库归属 |
| 业务链路 | Auth、REST、Storage、Realtime、Functions 配置及运行时 | 同一用户登录、写单、读取、上传下载、订阅，核对权限及数据。真实第三方登录单独记录渠道回调和会话 |
| 批量函数发布 | 本地 BatchDeploy.tsx、functionDeployment.ts 和 FunctionsPage.test.tsx | 新增与覆盖混合发布，检查每次完成后再发下一项，重试只补失败项，暂停后续跑不重复上传 |
| 数据库与文件恢复 | dbbackup、restore-copy、WAL CLI | 做基备后写入两批数据，按时间或 LSN 隔离演练并核对边界。另在维护窗口采集本地文件恢复点，核对对象与函数摘要，记录耗时 |
| 单机正常容量 | scripts/run-capacity-acceptance.sh、tests/capacity | 先固定镜像、数据和机器规格，再记录吞吐、P95/P99、错误率、CPU、内存和连接峰值。不能据此签收多机伸缩 |

## 4. 复验与合并记录

执行下列只读命令，进程在节点脚本第 41–47 行分派时返回 1 和 unsupported node operation。错误发生在解析 profile 和访问集群之前。仅 social-gateway 与 social-resize 仍支持 k3s 前缀。

```sh
bash scripts/install-supabase-node.sh k3s v3 plan --profile docs/examples/v3-single.json
```

合并后 go test ./... 通过，50 个包通过、16 个无测试文件。npm run lint --workspace apps/web 通过。前端 47 个文件 476 项通过。环境变量控制的真实 Docker、外部授权、云资源和性能演练不计为已验收。没有执行部署、生产写入或云资源变更。

本地合并前分支 backup/analytics-040-before-main-20261229025757，未提交工作和未跟踪文件保存在 stash 57e3d83d。恢复了单机批量发布、清理锁冲突重试、兼容错误处理及本地文档。保留 main 的数据库身份校验与登录兼容，未恢复已退役的集群批量发布路径。恢复的改动仍未提交。不要直接再次应用整个 stash。

## 附录：文档引用逐文件核查

范围为 V3 主页、k3s-v3、六份 v3-* 专项及 cluster-observability。去重提取明确给出仓库路径的 py、sh、service、go、timer 文件，逐个比较历史 Git 树和合并后磁盘。文件存在只说明有对应资产，不能证明旧版验收通过。

| 文件 | 引用文档 | ee402c47 | 当前 |
|---|---|---|---|
| `scripts/install-supabase-node.sh` | k3s-v3.md, v3-joint-recovery.md | 存在 | 保留，已移除 V3 分派 |
| `scripts/k3s/aliyun_permissions.py` | v3-joint-recovery.md | 存在 | 删除 |
| `scripts/k3s/demand_smoke.py` | cluster-observability.md | 存在 | 删除 |
| `scripts/k3s/project_services_smoke.py` | k3s-v3.md | 存在 | 删除 |
| `scripts/k3s/sbi-drill@.service` | v3-joint-drill.md | 存在 | 删除 |
| `scripts/k3s/sbi-drill@.timer` | v3-joint-drill.md | 存在 | 删除 |
| `scripts/k3s/sbi-v3-backup@.service` | k3s-v3.md | 存在 | 删除 |
| `scripts/k3s/sbi-v3-ha@.service` | k3s-v3.md | 存在 | 删除 |
| `scripts/k3s/v3.py` | v3-control-recovery.md, v3-docker-drill.md, v3-joint-drill.md, v3-joint-recovery.md | 存在 | 删除 |
| `scripts/k3s/v3_docker_runtime.py` | v3-docker-drill.md | 存在 | 删除 |
| `scripts/k3s/v3_docker_smoke.py` | v3-docker-drill.md | 存在 | 删除 |
| `scripts/k3s/v3_evolve_smoke.py` | k3s-v3.md | 存在 | 删除 |
| `scripts/k3s/v3_fault_smoke.py` | v3-fault-drill.md | 存在 | 删除 |
| `scripts/k3s/v3_ha_smoke.py` | k3s-v3.md | 存在 | 删除 |
| `scripts/k3s/v3_isolation.py` | v3-network-isolation.md | 存在 | 删除 |
| `scripts/k3s/v3_isolation_smoke.py` | v3-network-isolation.md | 存在 | 删除 |
| `scripts/k3s/v3_joint_smoke.py` | v3-joint-drill.md, v3-joint-recovery.md | 存在 | 删除 |
| `scripts/k3s/v3_manager_backup@.service` | v3-joint-recovery.md | 存在 | 删除 |
| `scripts/k3s/v3_move_smoke.py` | k3s-v3.md | 存在 | 删除 |
| `scripts/k3s/v3_read_smoke.py` | supabase-v3.md, k3s-v3.md | 存在 | 删除 |
| `scripts/k3s/v3_recovery_smoke.py` | k3s-v3.md | 存在 | 删除 |
| `scripts/k3s/v3_single_recovery_smoke.py` | k3s-v3.md | 存在 | 删除 |
| `scripts/k3s/v3_smoke.py` | k3s-v3.md | 存在 | 删除 |
