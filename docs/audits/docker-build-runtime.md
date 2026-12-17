# Docker 容器内存、镜像与构建实测

## 与本轮修改前的工作区对比

2026-12-12 在 Apple M4、Docker Desktop 的 Linux arm64 引擎上测试。Docker Engine 29.8.2、Compose 5.5.1、BuildKit 0.33.1，虚拟机可用 10 个 CPU、约 7.75 GiB 内存。启动时本机没有运行中的 Installer 项目。测试使用独立的项目、端口、凭据和数据卷，前后使用同一份数据库。macOS 目录挂载未能完成首次 PostgreSQL 初始化，因此两版均将数据目录和数据库配置目录放在相同的专用 Docker 卷中。原有项目和容器没有参与实验。

本次测量后移除了实验容器、命名卷和专用镜像标签。Docker Desktop 保持运行，未部署到其他项目。

### 逐个容器的实测数据

A 为本轮修改前的工作区，B 为包含内存优化和 Realtime 网络修复的最终版本。T 为加入网络修复前的调优版本。主表仅比较 A 与 B。

15 个项目容器的工作集在持续请求期间下降 **289.16 MiB**（14.2%），停止请求后下降 **319.57 MiB**（15.5%）。所有数值单位均为 MiB。差值为停止请求后的优化值减去原值，负数表示节省。[原始工作集采样](docker-runtime-samples.csv) 保留六轮共 132 组数据，时间从每个采样阶段的首帧开始计算。

| 容器 | 请求中 A | 请求中 B | 停止后 A | 停止后 B | 差值 | 镜像 A | 镜像 B | 镜像版本 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| analytics | 565.79 | 510.16 | 571.41 | 512.55 | -58.86 | 884.43 | 884.43 | 1.43.1 |
| api-gw | 37.51 | 31.11 | 45.15 | 30.32 | -14.83 | 249.05 | 249.05 | v1.39.0 |
| auth | 14.21 | 16.76 | 13.90 | 16.70 | 2.80 | 74.48 | 74.48 | v2.189.0 |
| auth-templates | 0.62 | 1.49 | 0.62 | 1.49 | 0.87 | 5.86 | 5.86 | 1.37.0 |
| db | 137.62 | 139.73 | 137.53 | 139.77 | 2.24 | 1,665.77 | 1,665.77 | 17.6.1.136 |
| function-log-collector | 9.85 | 9.90 | 10.27 | 10.18 | -0.09 | 248.56 | 149.19 | 本地构建 |
| functions | 74.83 | 76.86 | 58.71 | 65.34 | 6.64 | 1,027.02 | 1,027.02 | v1.74.0 |
| imgproxy | 18.67 | 19.12 | 19.21 | 19.37 | 0.16 | 306.56 | 306.56 | v3.30.1 |
| meta | 84.06 | 84.05 | 83.61 | 83.82 | 0.21 | 501.80 | 501.80 | v0.96.6 |
| realtime | 206.64 | 186.37 | 210.81 | 186.41 | -24.40 | 537.40 | 537.40 | v2.102.3 |
| rest | 114.94 | 29.51 | 118.25 | 29.27 | -88.98 | 627.14 | 627.14 | v14.12 |
| storage | 246.37 | 166.09 | 249.07 | 166.02 | -83.05 | 1,304.82 | 1,304.82 | v1.60.4 |
| studio | 205.40 | 198.85 | 214.24 | 203.29 | -10.95 | 1,569.34 | 1,569.34 | 2026.08.03-sha-022b374 |
| supavisor | 218.17 | 181.72 | 219.93 | 182.36 | -37.57 | 1,276.73 | 1,276.73 | 2.9.5 |
| vector | 102.30 | 94.63 | 107.47 | 96.23 | -11.24 | 186.87 | 186.87 | 0.53.0-alpine |
| **项目 15 个** | 2,031.10 | 1,741.95 | 2,060.05 | 1,740.47 | -319.57 | 10,465.83 | 10,366.46 |  |
| manager | 7.61 | 7.60 | 7.64 | 7.83 | 0.19 | 37.52 | 37.52 | 本地构建 |
| provisioner | 9.32 | 8.87 | 8.49 | 8.96 | 0.47 | 248.56 | 149.19 | 本地构建 |
| **控制面 2 个** | 16.91 | 16.89 | 16.49 | 16.93 | 0.44 | 286.07 | 186.70 |  |
| **全部 17 个** | 2,046.28 | 1,757.84 | 2,076.48 | 1,757.04 | -319.44 | 10,503.34 | 10,403.97 |  |

六轮正式请求 9,000 次，预热 180 次，全部返回 HTTP 200。每轮的 16 个带健康检查的容器都为 healthy，auth-templates 为 running，采样期间容器 ID 保持一致，未观测到重启或 OOM。下表的延迟按每轮正式请求的最近秩计算，工作集只统计项目的 15 个容器。

| 轮次 | 负载期间工作集（MiB） | 停止后工作集（MiB） | P50（ms） | P95（ms） | P99（ms） |
| --- | ---: | ---: | ---: | ---: | ---: |
| A1 | 2,019.39 | 2,029.01 | 6.76 | 17.13 | 24.02 |
| T1 | 1,754.84 | 1,748.45 | 7.19 | 16.09 | 23.70 |
| T2 | 1,726.07 | 1,718.39 | 6.99 | 15.28 | 19.24 |
| A2 | 2,067.57 | 2,083.72 | 7.11 | 15.52 | 18.96 |
| B1 | 1,774.24 | 1,766.78 | 7.15 | 15.49 | 19.69 |
| B2 | 1,714.98 | 1,700.85 | 7.28 | 16.75 | 24.81 |

停止请求后的主要降幅来自 PostgREST（88.98 MiB）、Storage（83.05 MiB）、Logflare（58.86 MiB）和 Supavisor（37.57 MiB）。Functions、Auth 和数据库分别多用 6.64、2.80 和 2.24 MiB。部分未直接修改参数的服务也出现波动。

停止请求后，15 个项目容器的匿名内存合计中位数从 1,788.90 降至 1,462.76 MiB。工作集和匿名内存同时下降。两组的延迟分布存在波动，不能据此承诺吞吐提升。

### 负载与口径

- 使用仓库 `self-hosted/v0.8.0` 的 Full 配置，PostgreSQL 17、Envoy、100 个数据库连接上限、本地 Storage、Realtime、Supavisor、Functions、Studio、Imgproxy、Logflare 和 Vector 全部启用。两版使用相同的官方镜像 ID。Logflare 1.43.1 经 Supabase 公开 ECR 导入，核对 Docker Hub 的 ARM64 清单和每层 SHA-256，清单为 `sha256:627d36cadbd18a0eee5e0508dd754335203f546cda3d216f95bbdf59cbabbd67`。
- 先完成数据库初始化、迁移与一轮预热，再按 A、T、T、A 顺序对照，用同样的负载对最终版 B 再测两轮。各轮都重新创建 15 个服务容器及两个控制面容器，等待 Compose 就绪。先请求 30 次，等 12 秒，随后每 100 ms 并发请求一组六个接口，最多四个并发连接，持续约 25 秒。每轮正式请求共 1,500 次。
- 经本机网关访问 `/auth/v1/settings`、`/rest/v1/`、`/storage/v1/bucket`、`/functions/v1/ping`、`/api/platform/profile` 和 `/pg/health`。测试函数仅返回一个小 JSON 对象。其余容器保持实际运行，并接受各自的健康检查。该负载不代表大文件上传、密集 SQL、大量 WebSocket 或长时间的日志写入。
- 从持续请求开始约 2 秒采第一组，停止请求 20 秒后再采一组。每组每 2 秒并行读取所有容器，连续采 11 次。采用与 [Docker stats](https://docs.docker.com/reference/cli/docker/container/stats/) 一致的 cgroup v2 工作集指标 `usage − inactive_file`，单位为 MiB。每版每阶段取两轮共 22 个样本的中位数。所有差值使用未舍入数据计算。合计先按同一时刻求和再取中位数。采样没有覆盖启动瞬间，无法据此推断峰值 RSS 或 Docker Desktop 虚拟机总内存。
- 镜像大小来自 `docker image inspect` 的 `Size` 字节数，除以 1,048,576。合计按镜像 ID 去重，`function-log-collector` 和 Provisioner 共用一份镜像。不同镜像仍可能共享层，所以差值不能直接当作实际释放的磁盘空间。共享情况可用 [docker system df -v](https://docs.docker.com/reference/cli/docker/system/df/) 核查。
- 在修复 Realtime 之前，单独为 A 和 T 做了一组关闭日志的 Standard 对照。每版预热 30 次后，四并发发送 600 次请求并在 20 秒后采样。13 个项目容器合计从 1,319.88 降至 1,061.14 MiB，加上控制面从 1,338.90 降至 1,078.54 MiB。Standard 使用短时突发负载，不能与 Full 相减来估算日志开销。

## 额外验证与故障复现

原有六个 HTTP 探针全部成功时，Realtime 容器也是 healthy，但经网关发起 WebSocket 握手仍可收到 503。A 与 T 均能复现。官方 Envoy 和 Kong 通过 `realtime-dev.supabase-realtime` 查找租户。原先为避免项目间容器命名冲突，渲染器移除了全局容器名，该名称也随之失去了项目内的 DNS 记录。

在隔离网络上临时补齐别名后，网关看到 `realtime` 和 `realtime-dev.supabase-realtime` 指向同一容器，原探针成功加入频道。最终渲染器在官方模板使用隐式默认网络时为 Realtime 添加项目内别名，保持全局容器名不设置。两轮 B 都直接使用渲染结果，在采样结束后验证 WebSocket 加入频道，并通过 Supavisor 会话端口 5432 和事务端口 6543 分别执行 `SELECT 1`。

## 调优参数与适用范围

| 服务 | 默认改动 | 取舍 |
| --- | --- | --- |
| Envoy | [`--concurrency 2`](https://www.envoyproxy.io/docs/envoy/latest/operations/cli) | 限制工作线程。保留 Kong 和自定义入口命令。 |
| PostgREST | [`GHCRTS=-N2 -A2m`](https://docs.postgrest.org/en/latest/explanations/ghc.html) | 缩小并行运行单元数量和分配区。 |
| Realtime、Supavisor、Logflare | [`ERL_FLAGS=+S 2:2`](https://www.erlang.org/docs/26/man/erl.html) | 每个 BEAM 实例使用两个在线调度器。 |
| Storage、Studio、Postgres Meta | [`NODE_OPTIONS=--max-semi-space-size=2`](https://nodejs.org/download/release/v24.19.0/docs/api/cli.html#--max-semi-space-sizesize-in-mib) | 限制 V8 年轻代半空间，可能增加垃圾回收频率。 |

此配置面向共享主机，保留数据库连接上限、请求与文件大小限制、服务清单及持久卷。没有设置容器硬内存上限。高并发或 CPU 密集场景应在实际负载下比较吞吐量和尾延迟。若需要上游默认值，在 `deploy/.env` 设置 `SUPABASE_RUNTIME_PROFILE=upstream` 并重建 Provisioner 容器。已运行的项目在相应服务被重新创建时才生效。计划内执行完整运行时同步可统一应用配置，同时可能更新官方模板并重启服务。

[渲染性质测试](../../apps/provisioner/internal/render/render_test.go) 对两种网关和 16 种服务组合检查配置差异，并验证显式参数的优先级。[运行时测试](../../apps/provisioner/internal/runtime/reconcile_test.go) 验证创建、切换到上游、再切回默认值时，生成的配置与已保存模板渲染结果一致。

## 完整 Docker 构建

| 项目 | 修改前 A | 最终版 B |
| --- | ---: | ---: |
| 完整构建，含依赖下载和镜像导出，各一次 | 287.32 s | 199.02 s |
| 其中 Go 依赖下载 | 269.7 s | 28.3 s |
| 其中 npm ci | 148.7 s | 182.1 s |
| 已有依赖，清空编译缓存后重新编译、打包及导出（三轮） | 16.82 / 13.65 / 15.97 s | 13.08 / 11.70 / 11.42 s |
| 上一行的中位数 | 15.97 s | 11.70 s |

完整构建使用 `/usr/bin/time -p docker compose --progress plain … build --no-cache --build-arg BUILDKIT_CACHE_MOUNT_NS=<独立命名空间> manager provisioner` 的真实经过时间。包含 npm ci、TypeScript 检查、Vite 打包、Go 依赖下载、两个 Go 程序编译、运行层安装和本机镜像导出。官方 Supabase 服务使用预构建镜像，不计其拉取时间。宿主机可选的 Nginx Agent 不在这两个 Compose 服务内。

为使比较条件一致，所有临时快照固定相同的本地基础镜像摘要，统一使用 BuildKit 随附的 Dockerfile 前端。基础镜像为 `node:24-alpine`、`golang:1.27-alpine`、`alpine:3.22` 和 `docker:29-cli`。第一轮未固定前端的尝试在外部下载期间取消，未计入有效样本。构建步骤并行，分项耗时不可相加。A 与 B 相差 88.30 秒（30.7%）。中间版本 T 的完整构建耗时 122.20 秒，Go 依赖和 npm 安装分别耗时 71.2 和 108.6 秒。三次结果受网络影响明显。

依赖就绪的编译复测按 A、T、T、A、A、T、B、B、B 的顺序进行。保留下载层，每轮为 TypeScript 和 Go 指定新的空缓存 ID，同轮两个 Go 入口共享缓存。日志确认每轮都实际执行了前端和两个 Go 编译步骤。T 的三轮分别耗时 13.21、12.49、15.15 秒。A 到 B 的中位数少了 4.27 秒（26.7%）。由于最终版在最后连续测量，基准顺序、文件系统缓存和主机负载可能影响结果。

Provisioner 最终层使用 Alpine，保留 CA 证书、wget、Docker CLI、Compose 插件和 Provisioner 二进制。通过构建阶段的 `docker compose version`、运行时项目配置校验和容器清单查询。Manager 保留原有嵌入式前端。三个 Dockerfile 都缩小了 Go 源码复制范围，使用 [BuildKit 编译缓存](https://docs.docker.com/build/cache/optimize/)。

## 此前的 ZIP 与交叉编译基准

| 指标 | 优化前 | 优化后 |
| --- | ---: | ---: |
| 函数 ZIP 部署的 Go 堆累计分配 | 147.5 MiB/次 | 73.5 KiB/次 |
| 同一 ZIP 的解包、落盘和校验耗时 | 44.8 ms | 48.7 ms |
| 三个 Linux arm64 二进制编译合计 | 8.02 s，空 Go 对象缓存 | 0.69 s，复用 Go 对象缓存 |

在 Apple M4、Go 1.27 上，ZIP 基准使用一个 20 MiB 的存储条目和一个解压后为 24 MiB 的 Deflate 条目。每组测量三次部署，取五组的中位数。Provisioner 将上传写入项目根文件系统上的匿名临时文件，逐项解压并复用 32 KiB 缓冲区。堆累计分配下降约 2,050 倍，增加了一次 ZIP 落盘。此数字衡量分配总量，容器峰值 RSS 仍需单独采集。

交叉编译使用三个 Docker 构建各自的 Go 源文件目录和 Go 编译标志。冷测量从空缓存开始，三个构建共享同一缓存。热测量给各入口源文件加一行注释，触发入口包重新编译。三个产物均为静态链接的 Linux arm64 ELF。该测量覆盖 Go 编译，完整 Docker 构建时间还受 npm、基础镜像、BuildKit 和导出镜像影响。

## 不变量和反例

1. **原始 ZIP 的身份取决于字节序列。** 设读取的字节分块为 `b₁…bₙ`。同一次复制向文件和 SHA-256 顺序写入这些分块，任一次短写或复制错误都会中止。归纳可得成功时两者处理的序列均为 `b₁ ∥ … ∥ bₙ`。因此读取分块由任意合法的大小构成时，成功返回的发布 ID 都等于完整原始 ZIP 的 SHA-256。
2. **成功暂存的解压数据总计最多 100 MiB。** 令 `S₀ = 0`，`dᵢ` 表示下一普通条目的声明大小。程序只在 `dᵢ ≤ 25 MiB` 且 `dᵢ ≤ 100 MiB − Sᵢ` 时开始写入条目。ZIP 读取器在读到 EOF 前验证解压长度，解压字节超出声明大小时返回错误。成功后 `Sᵢ₊₁ = Sᵢ + dᵢ ≤ 100 MiB`。失败路径删除暂存目录，只有后续独立的激活步骤发布当前目录。
3. **500 个条目是接受上限，解析期间可能超过。** 反例是一个包含 501 个空文件的合法 ZIP。标准库读取目录后才把条目交给 Provisioner 计数，整个归档会被拒绝。32 KiB 是复用的传输缓冲区大小，ZIP 元数据和解压器依然会分配内存。
4. **缓存命中取决于构建步骤的输入。** 在基础镜像和构建参数相同的条件下，修改仓库 `README.md` 不会改变三个 Dockerfile 复制的内容。旧 `COPY . .` 会把 README 加入每个 Go 编译步骤的输入，这就是无关改动触发重编译的反例。

## 本轮触及的历史缺陷

| 提交 | 对应测试 |
| --- | --- |
| `764af4d`、`80738e7`、`141a249` 常见 ZIP 布局、项目外层目录与显式目录 | [`TestFunctionArchiveLayoutsProduceTheSameRelease`](../../apps/provisioner/internal/projectfs/functions_test.go) 覆盖多个函数名、四种目录布局和系统元数据。`FuzzFunctionArchiveStreamPreservesBytesAndRejectsCorruption` 生成数据和读取分块并检查字节等价、校验失败与暂存清理。 |
| `70bf3ac` 缺入口文件的诊断 | [`TestFunctionArchiveDiagnosticsIdentifyMissingEntry`](../../apps/provisioner/internal/projectfs/functions_test.go) 检查多种入口误命名保留相应提示。 |
| `2aad340`、`4fd74cc`、`c82b315` ZIP 失败分类与文件路径脱敏 | [`TestFunctionDeployEndpointRedactsArchiveDerivedFilesystemPath` 和 `TestFunctionDeployEndpointRedactsArchiveDerivedWritePath`](../../apps/provisioner/internal/server/server_test.go) 校验 HTTP 诊断与日志的文件路径隐藏。ZIP 模糊测试覆盖损坏数据的不完整暂存清理。 |
| `d1eed98` 同步时复用本地 collector 镜像 | [`TestCollectorImageReuseIsIndependentOfOtherServices`](../../apps/provisioner/internal/render/render_test.go) 穷举两种网关、三种镜像引用和 Functions 开关，验证 Compose 渲染的镜像复用和拉取策略隔离。 |

`TestFunctionArchiveStreamEnforcesSizeLimits` 检查超出原始 ZIP、单文件和总解压配额的输入。`TestFunctionDeployEnforces25MiBZIPLimit` 通过实际 HTTP 处理入口验证 25 MiB 合法 ZIP 和多出一字节的流。此前的全部 86 条候选提交映射见 [客户端历史缺陷审计](client-historical-regressions.md)。
