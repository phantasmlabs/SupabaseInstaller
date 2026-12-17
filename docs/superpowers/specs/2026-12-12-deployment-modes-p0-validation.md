# 单机兼容、容量基线与节点端口隔离验收

2026-12-12 · [双模式设计](2026-12-12-supabase-deployment-modes-ha-dr-design.md) · [实施路线图](../plans/2026-12-12-supabase-deployment-modes-ha-dr-roadmap.md)

**P0 已完成单机回放和控制面跨版本升级验证。P1 已实现端口隔离，集群入口继续关闭。** 本轮以 `8575c27` 上已有的工作区改动为基线，保留原有安装参数、服务预设、资源配置和单机向导。只操作本次新建的隔离 Server。原生 Ubuntu 安装器整机升级仍需独立验证。

[上游与本地安装](#docker-实测与修复) · [单机压测](#单机容量基线) · [按节点分配端口](#p1-节点端口隔离)

## 接口与调度

| 输入或状态 | P0 行为 |
| --- | --- |
| 创建时省略 `deployment` 或显式传入 `{"deployment":{"mode":"standalone"}}` | 两种请求均创建本机单机项目。旧向导继续省略此字段，可提交给旧版 Manager |
| `ha` 或未知模式 | 分别返回 `422 DEPLOYMENT_UNAVAILABLE`、`422 INVALID_DEPLOYMENT_MODE`。不创建项目、不暂存证书、不启动安装 |
| 空对象、`null`、重复模式、调用者提供节点或代次、顶层 `deploymentMode` | JSON 和 multipart 的 `draft` 均拒绝，返回 `400 INVALID_REQUEST` |
| 已有项目缺少映射，或指向未支持的模式、其他节点或代次 | 可查项目和配置，健康显示 `UNKNOWN`。禁止本机探测、安装、配置、生命周期、Auth Admin、Functions 和工作区清理。读取错误保留重试机会 |
| 创建、启停、重启、删除 | 前三类继续返回 `202` 和操作 ID。删除成功才返回 `204`。`runtime` 保留数据与项目记录，`data` 校验完整项目名后删除 |

[公共契约](../../../internal/contracts/deployment.go) 只暴露模式，物理节点和代次由 Manager 保存。普通配置 PATCH 无法改写拓扑。[调度检查](../../../apps/manager/internal/deployment/standalone.go) 在接收操作、执行和已有恢复流程中读取持久化记录，只允许 `standalone/local/1` 使用原 Provisioner。重开数据库后排队操作仍按原项目 ID 解析。保持既有自动恢复范围，未新增启动时重装 Server 或自动重放删除的逻辑。

## 可重放的兼容性证据

| 检查 | 结果 |
| --- | --- |
| [SQLite 升级](../../../apps/manager/internal/store/deployments_test.go) | 用截至 016 的历史迁移建立旧库，执行 [017](../../../apps/manager/internal/store/migrations/017_project_deployments.sql) 及 [018](../../../apps/manager/internal/store/migrations/018_node_scoped_ports.sql)。项目身份、配置原文、版本 7/6、密钥密文、已用端口 8010、预留端口 8011 和运行中操作保持不变。重开不会修补已丢失的映射。映射写入失败回滚整个创建事务 |
| 首轮新旧 Manager 进程切换（截至 017） | 从 `8575c27` 编译旧版并启动，向临时库写入单机项目和排队的启动操作。再用新版连续启动两次，均通过 `/health/live`。对比项目、配置、密钥、端口、操作五张表，逐行相同。最大迁移版本从 016 升至 017，只有一条本机映射。本地替代端点收到 0 次 Provisioner 请求 |
| [脚本重跑](../../../scripts/test-install-supabase-manager.sh) | 临时目录内运行两次，逐字节比较 Manager 环境文件并递归比对项目文件。证书参数不变，控制面仍只有 Manager 和 Provisioner。两个脚本测试通过，系统服务和安装动作使用替身 |
| [渲染矩阵](../../../apps/provisioner/internal/render/standalone_compatibility_test.go) | 四种预设 × Envoy/Kong × compact/upstream，共 16 组。Custom 在基础服务上启用 Functions。将 P0 前的契约与当前契约分别用于同一版渲染器，完整输出摘要逐组一致。涵盖 Compose、端口、挂载、环境、模板和服务清单 |
| [异常目标](../../../apps/manager/internal/httpapi/deployment_test.go) | 前台和后台均校验。重启后拒绝陈旧目标，不向本机下发。配置任务只释放自己的租约。调度检查被取消时释放进程内锁，保留数据库租约供恢复。Functions 上传文件在任务失败状态写入成功后清理，取消或写入失败时保留 |
| 自动化回归 | 全仓 Go 测试、Manager 与 contracts 竞态测试、Go 构建与 vet、前端类型检查与生产构建均通过。Vitest 使用 3 个并发 worker，41 个文件共 405 项通过 |

[16 组摘要](../../../apps/provisioner/internal/render/testdata/standalone-render.sha256) 的文件 SHA-256 为 `dead811f3774053e22f708b9caa100bddae1ef0e544c5ac5f178665c9fc149d5`。原有渲染样本未因本次改动而更新。若未来出现差异，应先核对具体服务、端口和卷的变化。

本轮复用了本地 9 月分支中适用的保护逻辑、回滚修复和测试。迁移 017 与 `0e44c1b` 的版本逐字节一致。创建接口按 12 月设计采用嵌套的 `deployment.mode`，没有引入旧草案的扁平字段或备份功能。

## Docker 实测与修复

**官方 v0.8.6 和本地 v0.8.0 的 Docker 必测项均通过。** 包括配置变更与回滚 `TestConfigurationReconcile`、函数日志与收集器中断恢复 `TestFunctionLogs` 和 Provisioner 的故障回滚检查。两组退出码均为 0。可选的 Logflare / Vector 联合运行场景未启用。

使用独立 Compose 项目、临时目录、凭据和端口。环境为 macOS 上的 Docker Desktop，Linux arm64，Docker Engine 29.8.2、Compose 5.5.1。常规构建下载 Node 镜像缓慢，已中止该次构建。后续用本地运行镜像、当前源码交叉编译的 Linux arm64 二进制和新构建的前端资产生成专用测试镜像。

- **默认安装路径。** 首轮受镜像下载影响而中止。此后已按上游清单下载全部镜像，默认发现得到 `self-hosted/v0.8.6`，运行时模板摘要为 `c87827260338a6464ba6d37bd2c525fea26b03cca5d9e65948396fcfa72d0c4c`。真实运行发现该模板自带 `--event-worker`，旧逻辑再次追加时 Edge Runtime v1.79.2 拒绝启动。故障项目已自动回滚。[渲染器](../../../apps/provisioner/internal/render/render.go) 现在只保留一个 Manager 日志 worker 参数，其余启动参数保持不变。[回归用例](../../../apps/provisioner/internal/render/render_test.go) 覆盖上游选项、等号写法、重复及缺值，原有 16 个输出摘要未改动。
- **Realtime 抽查。** 上游 Realtime v2.177.1 启动时一度报告 Presence 注册表尚未就绪，之后容器健康检查通过。另用该测试项目的匿名密钥经网关建立 WebSocket 连接，加入临时频道并跟踪在线状态，收到 `presence_state` 和自己的 `presence_diff`。这是单次连通性检查，未证明持续订阅或故障接续。
- **缓存模板路径。** [独立测试夹具](../../../tests/integration/standalone_fixture_test.go) 只在显式启用时为临时项目预置仓库的 v0.8.0 本地模板。默认验收仍走上游版本发现。仓库已有的 57 文件模板经过历史定制。无参数校验仍明确报告与原始摘要不一致。对照原始提交 `241bb11c0627f2981746d37033f57dbfa81d29b0` 的完整 61 文件目录，通过显式指定该目录，`sh scripts/verify-template.sh /path/to/unmodified/docker` 已通过[清单](../../../internal/templates/manifest.json)中的 `af4f6b…`。本轮使用本机留存的完整原始副本，未改动任何模板或预期值。定制夹具另按运行时的文件集算法校验 `352fe4…`。
- **运行时缓存。** [模板源](../../../apps/provisioner/internal/officialtemplate/source.go) 在复用前检查文件类型、数量、大小和整套内容摘要。同进程内，显式刷新先写完整的新快照，再在锁内替换目录。修改、缺失、多余文件及符号链接的拒绝和刷新修复均通过测试。摘要检测文件与清单的偏差，无法证明两者同时被替换时的来源。
- **配置回滚。** 首次故障注入后容器已回退，Manager 仍保留候选版本 2，最后成功版本为 1。修复后从操作记录读取版本与租约，校验项目、任务、运行状态和所有权，再恢复配置与密钥。结果未知时保留可恢复状态。复测通过原有版本、运行文件、Auth 健康和容器 ID 断言。再次修改 OAuth 与 Functions 只重建相应服务。
- **单机中断窗口。** 一次复测中，Auth 容器替换后第一次通过网关访问 `GET /auth/v1/settings` 返回 503，间隔 1 秒后的探测成功。验收在 30 秒内只重试该只读探测的 502、503、504，保留失败日志且不重发配置变更。这说明单机容器健康与入口恢复存在时间差，后续多副本发布须在持续请求下统计中断窗口和错误率。
- **Functions 日志。** 独立 `make verify-function-log-pipeline` 通过，包括真实回调、日志归属、SQLite 快照和持久化恢复。[并发验收](../../../tests/integration/function_logs_test.go) 将正常请求与故意触发的异常分开发送，避免测试函数在返回成功响应前中止。重启收集器时使用与 Provisioner 相同的项目根目录解析挂载路径。掉线期间的丢失计数会持久化，恢复判据为新日志只写入一次、归属正确且历史丢失记录仍在。
- **验收资源清理。** 两个用例各自创建一个临时项目，按 `runtime` 删除时会保留数据卷。原脚本只记录最后一个项目，导致首个项目的卷残留。[验收脚本](../../../scripts/run-acceptance.sh) 已改为分别记录、按 Compose 项目标签清理并复查两组资源，保留产品的删除语义。修复后整套必测项再次通过，脚本退出码为 0。按三个 Compose 项目标签独立复查，管理服务和两个临时项目均未遗留容器、网络或卷。后续新增退出清理和[脚本隔离测试](../../../scripts/test-acceptance-cleanup.sh)，覆盖执行失败时保留原退出码、拒绝已有项目和异常标记、隔离宿主的项目目录与 Nginx 配置。

复测时使用[路线图中的命令](../plans/2026-12-12-supabase-deployment-modes-ha-dr-roadmap.md)。仅在隔离环境运行以下两条 Docker 验收命令，使用各自独立的测试镜像标签。第二条仍需要具备对应版本的运行镜像。

```sh
MANAGER_IMAGE_TAG=p0-upstream-test bash scripts/run-acceptance.sh
MANAGER_IMAGE_TAG=p0-cached-test SUPABASE_MANAGER_E2E_LOCAL_TEMPLATE=1 bash scripts/run-acceptance.sh
```

## 单机容量基线

此前的[单机实测](../../audits/docker-build-runtime.md)与[原始采样](../../audits/docker-runtime-samples.csv)的 B1/B2 轮次。Full、Envoy、v0.8.0、100 个数据库连接上限、每轮 1,500 次请求、最多 4 个并发连接。两轮 P95 分别为 15.49 和 16.75 ms，P99 为 19.69 和 24.81 ms，负载期间 15 个项目容器的工作集分别为 1,774.24 和 1,714.98 MiB。以上数字来自本次改造前的测试，仅用于单机对照。

### 可重放的订单负载

[容量脚本](../../../scripts/run-capacity-acceptance.sh) 新建独立控制面和临时 Server。[集成用例](../../../tests/integration/standalone_capacity_test.go) 通过 Manager 原有接口创建 Standard 项目，通过 Envoy 使用匿名密钥访问 PostgREST 和 Auth。数据库只在初始化、采样和核对时通过本测试项目的数据库容器访问。脚本拒绝传入已有项目和覆盖已有报告。

[固定负载 orders-v1](../../../tests/capacity/workload.go) 初始化 10,000 个可读订单和一条由 RLS 隐藏的记录，读写前先验证可见性。各档均发 30,000 次请求，其中 24,000 次按 ID 读取、3,000 次新增、3,000 次查询 Auth 设置。使用固定 ID 序列和金额计算规则，逐条验证返回值，写请求不重发。每档核对 PostgreSQL 中已写入 ID 的范围、数量与金额，主键保证唯一。压测请求不包含密码登录、真实交易数据、公网链路、长连接订阅或故障切换。

下表三组均在 Docker Desktop 的 Linux arm64 环境执行，分配 10 个虚拟 CPU、约 7.75 GiB 内存，PostgreSQL 17.6 的 `max_connections` 为 100。前两组使用 v0.8.0 本地定制模板。第三组通过官方发布发现安装 v0.8.6，使用默认 compact 参数。每个客户端同时只发送一个请求，记录所有请求的最近秩百分位数。吞吐为成功响应数除以实际耗时。CPU、容器内存和数据库连接均为单次采样，采样结束时间已核对在负载内。CPU 为项目容器用量之和，100% 约占一个逻辑核。连接数排除采样会话。

| 场景 | 并发 | 秒 | 成功请求/秒 | P95 ms | P99 ms | CPU % | 内存 MiB | 客户连接 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| v0.8.0 保留旧 Server | 4 | 6.79 | 4,419.05 | 1.465 | 2.144 | 233.07 | 1,306.23 | 20 |
| v0.8.0 保留旧 Server | 16 | 4.38 | 6,848.68 | 4.710 | 7.039 | 573.79 | 1,372.43 | 26 |
| v0.8.0 保留旧 Server | 64 | 7.03 | 4,268.41 | 30.525 | 52.231 | 620.87 | 1,394.49 | 26 |
| v0.8.0 新建 compact | 4 | 10.42 | 2,879.77 | 2.695 | 4.770 | 194.91 | 1,036.07 | 20 |
| v0.8.0 新建 compact | 16 | 6.93 | 4,327.06 | 7.180 | 10.683 | 376.16 | 1,072.17 | 26 |
| v0.8.0 新建 compact | 64 | 8.23 | 3,644.25 | 27.514 | 35.749 | 326.34 | 1,087.93 | 26 |
| v0.8.6 新建 compact | 4 | 7.63 | 3,932.24 | 1.593 | 2.510 | 213.01 | 1,089.68 | 19 |
| v0.8.6 新建 compact | 16 | 8.49 | 3,533.36 | 7.577 | 14.226 | 300.40 | 1,126.62 | 25 |
| v0.8.6 新建 compact | 64 | 7.81 | 3,843.37 | 25.468 | 42.019 | 259.21 | 1,115.91 | 25 |

**三组共 270,000 次请求，零失败，27,000 条新增记录均已核对。** [保留旧 Server](../../audits/2026-12-12-standalone-preserved.json)、[v0.8.0 新建](../../audits/2026-12-12-standalone-compact.json)和[官方 v0.8.6 新建](../../audits/2026-12-12-standalone-upstream.json)的报告包含服务版本、模板摘要和各接口分项。

**并发增加时尾延迟明显增长。** 官方 v0.8.6 从 4 提高至 64 并发后，吞吐仍在每秒约 3,500 至 4,000 次之间，P99 从 2.510 ms 升到 42.019 ms。两组 v0.8.0 在 16 至 64 并发之间都出现吞吐下降。每档只测试数秒，前两组测试期间宿主机还在下载其他镜像。数据可供回归对照和确定下轮采样区间，尚不足以定位瓶颈、比较版本优劣或承诺生产容量。后续应分离压测机，增加持续时间与重复次数，细测 16 至 64 并发之间的排队、连接池等待和 SQL 延迟。

### 复测方式与升级覆盖

在仓库根目录运行。下例默认构建本轮管理服务，需本机 Docker、Go 和相应运行镜像。输出路径必须是新文件。模板切换只影响隔离测试，省略 `SUPABASE_MANAGER_E2E_LOCAL_TEMPLATE` 走默认上游发现。

```sh
bash scripts/run-capacity-acceptance.sh ./official.json
SUPABASE_MANAGER_E2E_LOCAL_TEMPLATE=1 bash scripts/run-capacity-acceptance.sh ./compact.json
```

跨版本演练需要预先分别构建两个版本的 `supabase-manager` 和 `supabase-provisioner` 镜像，并使用不同标签。下例用 `baseline` 和 `candidate` 代表这两组本机标签。

```sh
MANAGER_IMAGE_TAG=candidate SUPABASE_MANAGER_E2E_UPGRADE_FROM_TAG=baseline \
  SUPABASE_MANAGER_E2E_LOCAL_TEMPLATE=1 bash scripts/run-capacity-acceptance.sh ./preserved.json
bash scripts/test-nginx-proxy-agent-restart.sh
```

- 旧版控制面由 `8575c27` 的 Go 源码构建，走 HTTP API 创建临时 Server，旧版数据库迁移到 016，新版加载到 018。使用相同的 Manager 卷、环境文件、项目目录和端口，在新版本连续两次重建 Manager 和 Provisioner。升级后仍可读取原项目与配置，部署方式为单机。两次均逐项检查业务容器 ID、启动时间、挂载与端口，核对运行文件和匿名密钥，并以旧密钥读取升级前写入的订单。未对原 Server 发起配置同步。旧版业务服务保留了旧版渲染参数。
- [Agent 进程重启测试](../../../scripts/test-nginx-proxy-agent-restart.sh) 默认运行两次当前版本。本次传入 `AGENT_BASELINE_BINARY` 指向从 `8575c27` 构建的原生可执行文件，第二次启动使用工作区源码。用临时 Unix 套接字验证站点创建、重启后链接和凭据内容不变、目录权限修复、站点移除。Nginx 校验和 systemctl 使用测试替身，全程不访问系统证书目录。
- 本机为 macOS。尚未覆盖 Ubuntu systemd、真实 Nginx 语法检查和外部 HTTPS。发布前须在独立 Ubuntu 虚拟机保留原配置和管理卷，连续重跑实际安装脚本，验证代理服务重启、站点访问及业务运行状态。

## P1 节点端口隔离

[迁移 018](../../../apps/manager/internal/store/migrations/018_node_scoped_ports.sql) 从已保存的部署映射导出端口归属，已分配端口和候选端口都按节点互斥，域名和 slug 全局唯一。候选记录同时绑定部署代次。已有占用或预留找不到合法映射时，迁移事务回滚，Manager 会暂停启动。应先核对并修复原始部署映射，避免把未知目标指向本机。

- [分配器与并发测试](../../../apps/manager/internal/ports/node_allocator_test.go) 以两个独立 SQLite 连接模拟同一节点竞争、跨节点复用及配置抢占。远端分配器必须绑定与目标身份一致的探针。缺少探针、身份不符或探测期间部署改变都会中止，不回退到本机。
- [存储层测试](../../../apps/manager/internal/store/node_ports_test.go) 覆盖 017 到 018 的保留和失败回滚、配置发布、旧 API 端口保留及连接池别名。发布时在同一事务内同步域名与已生效端口，再清除候选预留。创建请求无法抢占候选域名。
- [配置任务测试](../../../apps/manager/internal/configuration/deployment_guard_test.go) 覆盖执行前和执行期间被替换的旧任务。配置准入绑定目标，发布时校验操作身份、状态及租约。迟到的成功响应不能发布新任务的端口或清掉其预留。
- 本轮全仓 38 个 Go 测试包通过，20 个包通过 Manager、契约、渲染、官方模板及压测代码竞态检查。另对 Provisioner API 与运行时执行竞态测试。带集成标签的 vet、构建、前端生产构建及两个安装脚本测试均通过。

远端探针仍为模拟实现。节点注册、信任与撤销、跨机请求、多机故障域、自动切换和恢复尚未开放，也没有对用户已有 Server 执行升级。
