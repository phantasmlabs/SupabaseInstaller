# 同机数据库高可用演练

> 历史记录。原生 HA 实验、离线迁移和区域恢复工具已退出主线，以下旧命令不适用于当前发行包。当前操作见 [V3 手册](k3s-v3.md)。

本实验只在一台 arm64 Docker 引擎内运行。每次新建三套 PostgreSQL 数据卷、三成员 etcd、两个 Envoy 写入口和探针。常规切换实验还会启动 GoTrue、PostgREST，全程独立于 Manager 运行。暂存引导演练另用临时 Manager 和三台回环 Agent。两条路径都不读取已有项目配置，也不向现场安装器注册实例。退出时删除本次资源。

**适用范围**是验证镜像与数据库控制器组合、角色判断、写入语义和故障后的连接恢复。容器共享一台宿主机、一个 Docker 引擎和本地存储。不能据此开放生产集群安装、承诺跨主机可用性或证明物理机断电后的隔离。

## 运行准备

需要仓库 go.mod 指定的 Go 工具链、Python 3、Bash、curl、Docker CLI 和本机 Unix 套接字。运行前确认引擎有足够空闲内存和磁盘空间。测试环境为 Docker Desktop arm64，分配内存 8 GiB。建议单独运行，避免给其他项目造成资源压力。

本地需预先缓存以下 arm64 镜像。脚本检查镜像 ID，并按 ID 创建容器，禁止自动拉取。精确 ID 见 [fixture.py](../../scripts/ha-lab/fixture.py)。

- `public.ecr.aws/supabase/postgres:17.6.1.156`
- `envoyproxy/envoy:v1.39.6`
- `postgrest/postgrest:v14.18`
- `supabase/gotrue:v2.199.0`

先从仓库根目录运行离线单元测试。它不需要 Docker 或依赖缓存。

```bash
python3 -I -B -m unittest discover -s tests/ha
```

以下命令在临时目录保留约 21 MiB 公开依赖和一份新报告。`--fetch` 仅从 Alpine 与 PyPI 的文件站下载缺失的锁定包，不调用 Docker。版本、大小、URL 和 SHA-256 见[依赖清单](../../scripts/ha-lab/deps-aarch64.json)。已下载文件逐个复核，不自动覆盖不匹配的文件。离线环境可以预置同名文件并跳过此步。

```bash
work="$(mktemp -d)"
scripts/run-ha-acceptance.sh --cache "$work" --fetch
scripts/run-ha-acceptance.sh --cache "$work" --check
scripts/run-ha-acceptance.sh --cache "$work" --report "$work/result.json"
cat "$work/result.json"
```

`--check` 在断网容器内校验 etcd 3.6.10、Patroni 4.1.0 和驱动能否启动或导入。正式演练会重复预检。离线 APK 安装使用镜像内的签名检查，禁用安装脚本。只从 Python 包拷贝运行需要的模块和配置，不在宿主机执行包安装程序。锁定的 Alpine 包被上游移除时须使用已验真的缓存，更新依赖需要重新演练。

## 从三台临时 Agent 的暂存文件引导

准备好上面的依赖和本地镜像后，选一个尚不存在的报告文件名。

```bash
make test-ha-staged-bootstrap HA_CACHE="$work" HA_REPORT="$work/staged-bootstrap.json"
```

1. [实验入口](../../scripts/ha-lab/staged.py)编译测试专用 Go 进程，创建临时 SQLite、管理员会话、三个回环 mTLS Agent 及独立工作目录。按正常 HTTP 路由注册节点、预留、复核、暂存。容量和端口使用模拟主机数据。命令行不提供 Manager 地址、生产预留 ID、外部配置文件或指定资源名称的选项。
2. [引导核验](../../internal/habootstrap/assemble.go)按 Manager 保存的原始预留和尝试记录逐字节检查三个文件。每次启动前重新向三台 Agent 发起文件复核，并重读原件。脚本只允许与内置合成方案完全一致的预览。范围为全新实例、严格同步、64 个数据库连接、A 引导、B 与 C 物理克隆、两个内部写入口。容器使用实验生成的凭据，不向宿主机发布端口。
3. 第一轮在种子库完成初始化并退出后注入中断。清理容器、网络与命名卷，按本次标签复查无残留。其余错误均中止实验。第二轮沿用同一有效预留和 scope，为所有卷分配新的归属标记，检查 PostgreSQL 系统标识已变化。已有同名卷会阻止启动。
4. 核对三份数据卷、三份配置卷和三份 etcd 卷，检查仲裁、唯一主库、严格同步备库和两个写入口。使用合成探针角色经入口 A 写入，要求入口 B 和两个备库都能读到确认记录。
5. 选取未承担同步确认的物理备库，核对卷归属后停止该容器。在主库和同步备库仍健康时，经入口 B 提交第二笔。启动原容器，复核实际挂载、数据库系统标识、严格同步策略、两个入口和两备的完整记录。此步骤不会重跑种子初始化。
6. 清理 Docker 资源，通知临时 Manager 撤销三份暂存并释放预留。收到匹配的清理回执且测试进程成功退出后才写报告。可参考[首次引导](../../tests/ha/evidence/staged/2026-12-13-bootstrap.json)和[增加原卷重启后的复测](../../tests/ha/evidence/staged/2026-12-13-replica-restart.json)。`staging.elapsedMs` 从有暂存记录后开始，包含中断、清理和数据库重试，不包含编译、初始预检和最后的暂存释放。

本路径只验证数据库引导。不能用于非空数据卷、备份恢复、生产主机或业务流量切换。种子库执行与 Agent 相同的 [JWT 兼容迁移](../../internal/hapgseed/jwt_claims.sql)，在 GoTrue 尚未启动时要求报告中的 `authUIDReadsClaimsWithoutGoTrue` 为真。用户令牌和 RLS 需看常规切换实验。

## 从持久分配重新引导

```bash
make test-ha-allocated-bootstrap HA_CACHE="$work" HA_REPORT="$work/allocated-bootstrap.json"
```

此路径使用独立的临时 Manager。它先更改一份暂存文件，验证分配被拒绝，恢复原件后再分配。第三台 Agent 暂时拒绝清理。关闭并重开 SQLite，重建 Manager 路由及节点服务，验证同一请求只得到原分配、端口仍受保护、清理未完成时不能释放。随后恢复第三台，清完三份文件，再次重开数据库。

随后在同一分配上[准备 Server 身份](ha-preflight.md#准备-server-身份)。模拟 C 的构建信息不可读、准备成功后回执丢失、错误主密钥及 Manager 重启。核对密钥恢复与错误拒绝，并独立计算启动清单摘要。脚本仅接受固定实验拓扑。实验使用单独的合成凭据，项目密钥留在 Go 测试进程内，不经管道传输给 Python 或 Docker。

每次启动前复核分配、清单和三个节点。实验从已保存的数据库配置启动，核对固定模板，注入种子中断，按归属清理，原卷重启备库并对账。最后检查准备状态下不能释放、退役后无法读取密钥和再次激活、重复释放幂等以及端口归还。参见[持久分配首次实测](../../tests/ha/evidence/staged/2026-12-13-allocated-bootstrap.json)和[加入身份与密钥后的复测](../../tests/ha/evidence/staged/2026-12-13-allocated-server.json)。超过 15 分钟的归属由存储测试推进模拟时钟核对。

## 从节点工作目录引导

按上文准备离线缓存 `$work`，每次使用新的报告文件名。

```bash
make test-ha-workspace HA_CACHE="$work" HA_REPORT="$work/workspace.json"
```

在[持久分配引导](#从持久分配重新引导)基础上，让三台回环 Agent [准备工作目录](ha-preflight.md#准备节点工作目录)。每次启动前复核三席，从临时节点读回文件，核对摘要、Manager 渲染结果和固定实验拓扑，再将读回的配置交给隔离容器。etcd 使用独立测试证书。Agent 私钥、项目密钥及宿主机数据目录都不传给容器。

第一次初始化后中断，清理本轮 Docker 资源，再用同一组配置和新的临时卷重试。检查一主两备、两个写入口及停掉 C 后的严格同步写入。C 使用重启前的卷追平记录后，清理实验资源和三席工作目录，退役临时身份并释放分配。[本机报告](../../tests/ha/evidence/staged/2026-12-13-allocated-workspace.json)只覆盖单引擎引导，实际跨机挂载与主机断电恢复需单独验收。

## 单机模拟整席掉线

只有一台机器时，可先运行下面的隔离演练。按上文准备好缓存目录 `$work`，每次使用新的报告文件名。实验不会接入已有项目或真实节点。

```bash
make test-ha-dcs-tls HA_CACHE="$work" HA_REPORT="$work/dcs-tls.json"
```

此入口沿用[持久分配引导](#从持久分配重新引导)，仅接受固定的严格同步实验拓扑。先核验原始启动清单，再用[双向 TLS 配置](../../internal/haconfig/dcs_tls.go)保护 etcd 成员之间、Patroni 到 etcd、网关回连和探针请求。报告保留原始 `configSHA256` 和派生配置的 `dcsTLS.configSHA256`，都不含证书或密钥。原预览、单机安装和其他演练入口不变。

每次全新引导都由[临时签发器](../../internal/hapki/issue.go)生成三组独立 CA。服务端、成员通信、客户端各有信任范围。签发器只通过管道将叶子证书、私钥及公有根证书交给本轮脚本。CA 私钥不导出。叶子证书有效期不超过 24 小时。每个服务只获得对应文件，私钥以 0600 权限写入容器可写层，位于数据卷外。探针不持有成员私钥。临时证书不用于生产。

| 阶段 | 通过条件 |
| --- | --- |
| 通信准入 | 三台均通过认证查询 etcd v3，确认集群、任期和选举结果一致。拒绝明文访问、无证书、错服务名、使用客户端凭据冒充仲裁成员。反例前后都要求同一端点正常响应 |
| 单票故障 | 找出正在任职的 etcd 主节点并停止。剩余两台任期递增且达成一致，保留 PostgreSQL 写主。等待超过 30 秒租约后再从另一条路径提交，核对两台备库 |
| 整席掉线 | 六个客户端持续向共享写地址提交，成组停止 A 席的 PostgreSQL、etcd 与 Envoy。B、C 选出唯一新写主，时间线递增，另一台成为同步备库。通过 B 入口和共享地址核对所有回执 |
| A 席重入 | 移除旧数据库容器，保留其两块命名卷隔离。恢复 A 的 etcd 与入口，在新数据卷和配置卷上从当前写主克隆 A，使用独立客户端身份。确认 A 只能作为备库加入，原入口可以提交 |
| 仲裁丢失 | 同时停止两台 etcd，观察降级，超过租约后确认三个数据库节点和两个入口都不能写入。恢复后核对原集群和成员身份、严格同步、七笔阶段探针及全部并发回执 |

`seatLoad` 记录六个客户端各自确认的笔数、重试次数、按原键查回的结果、逻辑延迟和最长相邻确认间隔。每个客户端只保留一笔待确认操作，断线后以相同序号和内容重试。脚本在 A 离线、重克隆、仲裁恢复三个阶段按总数和有序内容 SHA-256 对账。延迟包含 Docker 调用、连接与重试开销。该小规模探针用于检查故障期间的写入语义，不能代表吞吐上限或生产 RTO。

**边界**　本轮只保护 etcd 相关链路。数据库复制、Patroni REST 和业务入口的跨主机 TLS、证书轮换与吊销、真实电源和磁盘隔离仍待验证。重克隆依赖实验脚本确认旧容器已停止并移除，签发新证书不会自动吊销旧证书。此脚本没有跨主机控制权限。生产放行要求见[实机验收](ha-host-acceptance.md)。

见[本轮脱敏报告](../../tests/ha/evidence/dcs/2026-12-13-dcs-tls.json)及[本机验收记录](../superpowers/specs/2026-12-13-local-ha-validation.md#单机模拟整席掉线)。

## 同一次故障对比重试策略

按上文准备离线依赖。这个独立入口重跑整套双向 TLS 和掉线演练，保留原六路固定间隔对照，同时加入六路协调退避客户端。

```bash
make test-ha-reconnect HA_CACHE="$work" HA_REPORT="$work/reconnect.json"
```

两组交错启动，使用相同 SQL、角色、共享 Envoy 写地址和单笔在途限制，不经过 Supavisor。每路先确认至少三笔。停止 A 席后，等待幸存入口探针成功，每路再确认至少四笔。实验客户端在同一进程协调，首发不受重试锁限制。

- `fixed` 在失败后固定等待 350 毫秒。`coordinated` 共享一个重试名额，首次等待 350 毫秒。后续失败使等待上限翻倍，封顶 1.5 秒，在上限的 75% 到 100% 内随机取值。探测成功后依次放行排队的重试。
- `retryComparison` 从发出停止命令开始计时。`fencedMs` 为确认三个容器都已退出的耗时。只有此后发起并确认新建记录的请求才计入恢复，晚到的响应和凭原键读回的旧记录除外。`firstNewWriteMs` 和 `allClientsWritingMs` 分别取组内最早和最晚的首次新写确认时间。该观察点不代表硬件隔离。
- `attemptsPerRow` 为总尝试除以确认笔数。`peakRetriesPerSecond` 为滑动一秒内的最大重发数。`totalQueryMs` 和 `totalRetryWaitMs` 为各路耗时相加，不能当作故障持续时间。`seatLoad` 汇总 12 路，偶数编号为对照组，奇数编号为协调组。

对照时同时检查确认笔数、恢复时间和每笔尝试数。两组共享资源，不能据此推算独立部署的吞吐。见[两次实验记录](../superpowers/specs/2026-12-13-local-ha-validation.md#同一次故障对比重试策略)。

## 复用 Installer 的数据库配置

脚本通过 `go run -buildvcs=false ./scripts/ha-lab/render` 运行[共用渲染器](../../internal/haconfig/render.go)。为每次实验生成唯一 scope 和隔离网络的服务名。测试客户端只在内存中注入本轮凭据和专用逻辑槽设置。报告中的 `configSHA256` 只覆盖不含凭据的配置。主实验先使用异步策略，之后切到严格同步。[连接池联动实验](replica-lab.md#主库硬停时的连接恢复)从首次引导就使用严格同步并通过 Patroni API 核对。管理页使用同一渲染器，实际节点、端口、连接数和初始化来源由预留方案决定。

## 验证内容

1. 生成随机实验名、Patroni scope 和临时口令。用 Supabase 原版入口及仓库内六份 SQL 初始化一次，再由 Patroni 接管。两台备库通过物理复制独立克隆，`db-config` 仅在实验内复制，比较根密钥一致性，报告不包含密钥或其摘要。
2. 两个 Envoy 使用 Patroni 的 [`/primary` 接口](https://patroni.readthedocs.io/en/latest/rest_api.html) 判断写入资格。禁用无健康上游时的兜底转发，健康检查失败后关闭旧连接。分别比对 etcd 租约、数据库系统标识、恢复状态、只读设置、复制连接、两个入口实际抵达的服务器和 Patroni 角色。
3. 用 GoTrue 执行真实迁移并注册两名用户。GoTrue 的用户接口与 PostgREST 持续复用首次签发的令牌。授权账号应看到自己全部已确认的记录，第二名用户应读取空集。策略调用 `auth.uid()`，额外记录迁移前后该函数能否读取 `request.jwt.claims`。仅完成数据库初始化时，不应据此假定 Auth 已就绪。
4. 在异步与严格同步两种策略下逐笔记录写入确认。短暂停住两台备库，对照异步响应和严格同步的 `SyncRep` 等待。客户端单次耗时包含进程与网络开销，样本量仅适合检查行为。
5. 检查数据库角色、内部数据库、扩展、物理槽及本地 WAL 归档。用 PG17 [可切换的逻辑复制槽](https://www.postgresql.org/docs/17/logicaldecoding-explanation.html#LOGICALDECODING-REPLICATION-SLOTS-SYNCHRONIZATION)，将 `pgoutput` 解码得到的插入键和确认清单核对，允许重放旧键。实测新主重放过一个已消费的键，因此消费者需要去重。此处不运行 Realtime 服务或客户端。
6. 对同步候选只提交一次计划切换，并将等待 HTTP 回复的时间限制在一秒。即使回复丢失也只观察租约、角色和两个写入口，确认原连接断开、目标可写、旧主回到只读状态且时间线前进。
7. 停掉一个写入口，验证双主机 SQL 客户端重连、PostgREST 与 GoTrue 仍能读取、数据库主库不变。随后让一台非同步备库暂停 WAL 回放，形成超过 256 KiB 的回放差距，强制停止主库容器并确认其退出。只观察 Patroni 自动选主，不提交提升请求。解除注入的回放暂停，再验证同步写入及原令牌。失败主库的卷保持离线，新建空卷重新克隆。
8. 停掉两名 etcd 成员，观察主库撤销写资格、其余节点未提升以及两个写入口拒绝写入。恢复仲裁后再次核对唯一主库和全部确认记录。

实验给两个 Envoy 配置同一个内部服务名 `writer`，GoTrue 连接此名称。SQL 和 PostgREST 仍分别验证双主机连接串。初次扩展测试中，GoTrue v2.199.0 在双主机连接串的第一个名称无法解析时持续报错。部署前应单独演练每种客户端实际使用的服务发现方式及故障时的 DNS 行为。Docker 网络别名只在这里的临时内部网络中有效。

## 可选的网络隔离与单机副本

两项均需 `--report`，可以单选，也可在同一轮基础演练结尾依次运行。

```bash
scripts/run-ha-acceptance.sh --cache "$work" --partition --standalone-copy --report "$work/extended.json"
```

- `--partition` 在严格同步模式下设置 [Patroni 的 `primary_stop_timeout`](https://patroni.readthedocs.io/en/latest/dynamic_configuration.html) 为 3 秒，确认三成员读取的配置及 30 秒租约后，复核当前主库只加入本轮的内部网络，再断开其唯一网络。该参数允许 Patroni 在停止超时后强制终止 PostgreSQL，仅供本实验使用。通过本机 Docker 在原容器内查询 SQL。只有观察到原主只读，或同时确认 PostgreSQL 进程及 PID 文件均不存在，才接受后续的新主观测。若先看到新主、原主重新可写或候选不符，演练失败。原主不会直接重新接网，先停掉并通过新卷克隆。采样可以发现异常，无法替代硬件隔离。
- `--standalone-copy` 在三节点重新健康后从当前写主执行 `pg_basebackup`，拷贝到独立空白卷并运行 `pg_verifybackup`。只读复制本次实验的数据库配置和根密钥。另一个无网络容器通过镜像原始配置直接启动 PostgreSQL，不运行 Patroni 或初始化脚本，检查系统标识、确认清单、两个 Auth 用户及密钥一致性。独立副本提交一条新记录，再确认源集群未写入它。该过程没有迁移生产流量和应用资产。
- 在首次同步期间，即使 `synced=true`，临时槽也不能用于切换。实验持续解码新快照，等到持久化且未失效才允许候选参与。多次切换前，若已降级备库仍持有未同步的旧本地逻辑槽，脚本先核对当前主库、备库只读身份和确认清单。仅对该实验备库执行新卷克隆，旧卷保持离线。同步候选的故障转移槽必须可用才注入下一次主库故障。

## 读取结果与边界

本轮证据见[同机验证记录](../superpowers/specs/2026-12-13-ha-lab-validation.md)。所有断言和资源清理均成功后才创建报告。检查 `observations` 中的时间线、主库、逻辑事件、归档段与故障时间，按 `writes` 对照逐笔确认。硬停止开始到观察到新主的时间和首次写入且两名用户权限恢复的时间分别记录，后者包含主动解除备库回放暂停的等待。它们是该轮抽样结果。严格同步需要可响应的备库，异步的故障丢失上限尚未测定。

- 硬停演练强制停止旧主容器，禁用自动重启并保持原卷离线。网络隔离演练分别观察原主本机状态与新主接管。尚未验证跨主机网络分区、物理断电、watchdog、失控旧进程或出站对象写入的隔离。除双向 TLS 演练中的 etcd 链路外，实验容器内部仍有明文通信，仅可在受限实验网络使用。
- 本脚本只覆盖 SQL、GoTrue 与 PostgREST 路径。另有[连接池与 Realtime 联动实验](replica-lab.md#主库硬停时的连接恢复)。仍需验证 Manager 和节点代理对账、选配直连、跨故障域备份与异地恢复。每个主库使用独立的本地归档目录，未建立跨时间线连续仓库。
- 实验仅使用随机前缀 `sbi-ha-` 和标签 `io.supabase-installer.ha-test`。容器无宿主机端口、宿主目录挂载或 Docker 套接字挂载。程序仅删除本轮创建且跟踪的容器 ID、网络 ID 和复核过标签的命名卷。不执行全局清理。不可捕获的进程终止和 Docker 引擎断连可能遗留资源，按本次运行标识核对归属后再处理。

## 一次运行本机故障演练

准备上文的 arm64 镜像和校验缓存，并按[应用实验](replica-lab.md)缓存 Supavisor、Realtime 等镜像。先确认当前 Docker 上下文为本机。新建目录只存本次报告，已存在的路径会拒绝使用。

```bash
make test-ha-local-faults HA_CACHE="$work" HA_REPORT_DIR="$work/faults-$(date +%s)"
```

- `test-ha-tablespace-full` 用单独 PostgreSQL 的 8 MiB tmpfs 表空间触发 SQLSTATE 53100。验证错误事务回滚、释放空间后的新提交及重启。不会填满宿主机或集群 PGDATA。
- `test-ha-witness-terms` 和 `TestEtcdVacancyDocker` 分别运行独立见证进程和常驻控制器。真实 etcd 和 mTLS，模拟设备隔离。控制器用例模拟备库及提升，每任显式登记。见证、常驻控制器、Patroni 分开验证。
- `test-ha-seat-outage` 先停止 PostgREST 并验证数据库仍能写入、任期未变。随后同时终止 A 席数据库、etcd 和写入口，要求 B/C 在 A 仍停止时完成严格同步写入、原 JWT 读回与用户隔离。故障恢复阶段由实验脚本重启入口和投票成员，以新卷重建旧主并检查无自动回切。
- `test-ha-partition-copy` 包括计划切主、落后备库排除、失去多数和整机网络接口断开。断开对象仅为实验主库容器。严格同步时预设 Patroni primary_stop_timeout 为 3 秒。通过本地容器探针观察旧主先降级，随后核验多数侧新主和独立物理副本。
- 两次 `--auto-realtime` 分别覆盖新建和已有租户，故障前只对本次的 Realtime 容器设置 Docker on-failure:20。要求原容器重启计数增加，随后通过原 JWT 补读、订阅和三席数据核对。客户端负责重新订阅。此选项不修改安装器默认策略。

各子命令失败时停止并保留已完成的报告。单独运行集群目标时分别指定 HA_CACHE 和新的 HA_REPORT 文件。用例没有启动生产 Manager，不能验证 Manager 故障恢复后的状态同步。

## 联合接管与 Realtime 跨席迁移

可独立运行以下两个目标。它们也纳入 `test-ha-local-faults`。沿用前文的 arm64 离线缓存，第二个目标需要新目录。

```bash
make test-ha-joint-takeover HA_CACHE="$work"
make test-ha-realtime-move HA_CACHE="$work" HA_REPORT_DIR="$work/move-$(date +%s)"
```

联合接管在一个禁用外部网络的临时 Linux 容器中运行，使用独立目录、SQL 端口和 PostgreSQL 17 进程。A 同步复制到 B，C 从 B 级联复制。真实单成员 etcd 保存主租约，常驻控制器经 mTLS 与备库、独立见证进程和写许可接收端通信。

1. 两端采样绑定成功后撤销 A 的租约，保持 A 可写。必须出现隔离未确认告警，任何提前提升或写许可都会导致失败。
2. 立即停止 A。见证检查进程和数据目录，读取 pg_controldata 和 pg_waldump，核对系统标识、时间线及 WAL 尾部与事前记录的持久化位置一致。只有满足条件才签名。
3. 控制器取得保留权后，B 端再次核验见证与 etcd 记录，执行 pg_promote。以仅当键不存在时才成功的事务创建新租约对应的主键，核对实际时间线和同步复制。
4. 验证仅 B 收到有效签名授权，随后直连 B 写入，确认 C 处于恢复状态且读到切换前后的记录，A 不可连接。

该场景使用 SQL 和 etcd 测试适配器代替生产 Patroni 调用，进程锁由单测试实例代替。电源锁定及卷独占为模拟。它不覆盖真实负载均衡入口，也不等同于实机控制器安装验收。

`test-ha-realtime-move` 在三个独立的应用网络命名空间里预置监督进程。分别运行新建 Supavisor 租户与迁移已有 Supavisor 租户两种场景，Realtime 自身从空白项目初始化一次。三席使用相同的受限凭据和租户指纹。故障后不得手动启动或替换应用容器。根据同一 Linux 内核的单调时钟核对旧席结束时间和新席开放时间，验证第三席未激活、非活动席端口拒绝连接，以及数据库会话锁只有新主持有。

该演练使用实验 Patroni 主库探针和产品 SQL 资格检查。它不替代真实主机上 Agent 的 mTLS 写入口、systemd 或独立物理机的隔离试验。两个实验的自动选主来源不同，不能据此声称已经把独立见证和 Realtime 纳入同一次全链路故障。

## 控制器与 Realtime 同故障联动

```bash
make test-ha-linked-realtime HA_CACHE="$work" HA_REPORT_DIR="$work/linked-$(date +%s)"
```

此目标也由 `test-ha-local-faults` 运行。使用本机 arm64 引擎、前文锁定的依赖、PG17、Realtime 及 Storage 镜像，内部 Docker 网络不发布端口。请使用新报告目录。每种故障单独启动临时集群，退出时只清理本轮资源。

- `lease.json` 在原主仍能写时撤销主租约，见证必须拒签。等待 A 关闭订阅、释放会话锁且三席端口均关闭后，再停 A。这个停机动作由实验驱动，不能把其等待时间算作自动恢复指标。
- `crash.json` 在主租约仍有效时立即停 A，实验续租进程观察到 postmaster 停机后停止续租，等待 12 秒 TTL 自然到期。没有人工提升、手动启动 B 或显式删除租约。
- `partition.json` 让 A 的租约续签和 Agent 的 etcd 观测都通过独立的 `dcs-link-a` 容器。确认控制器已固定两台副本后，用 Docker 断开该容器唯一的内部网络，保留客户端到 A 的连接路径。检查 SQL 和 Realtime 在旧租约到期前关闭。旧主仍可写时，见证必须拒签。实验再停 A，B 获准后恢复链路，检查原路径读到 B 的租约，且只有 B 接受写入。
- 三种故障都在 A 上收到事件 11 后注入。B 只有在获得控制器签名许可、当前 etcd 记录匹配且本席 PostgreSQL 可写时才启动服务。核对切换缺口中的记录 15、重订阅后的事件 21、用户行级隔离、C 上五条记录及各席会话锁。
- 最后停止控制器续签。在 B 主租约仍有效、数据库仍可写时，许可过期必须使 B 断开已有 WebSocket、收回 SQL 转发、释放会话锁且三席均无监听。报告仅在所有断言和清理成功后写入。

三个 provisioner 进程以 node serve 模式启动，使用独立身份和状态目录。切换前后均通过 mTLS 核对节点心跳，B 经 mTLS 接收控制器签名许可并写入历史，C 不得生成授权记录。控制器完成预留后启动 B 的 Patroni 守护进程，自主抢锁并执行内嵌的 `pre_promote`。检查一次性凭据、拒绝重放、新主租约和时间线。停止应用授权续签后，再次核对同一 Patroni 进程的 `/primary` 和 DCS 心跳。应用网络只能经 Agent 写入口访问数据库。在 A 活动、空窗、B 接管及许可过期后检查 6401–6403 的 PostgreSQL TLS 握手，始终禁止直连 5401–5403。

联合实验在同一临时容器中运行三个 PostgreSQL 进程、三个 Agent 和一个 etcd。A 同步到 B，C 级联跟随 B。见证是独立进程。实验构建通过 Go overlay 将宿主机 Docker 探测替换为 SQL 和 etcd 查询，适配本地端口并跳过宿主机工作区锁。使用预置身份，不挂载 Docker 套接字。A 的原租约由实验驱动维护，A 和 C 未预启动 Patroni。硬件隔离、独占卷、systemd 和真实跨机网络仍需另验。

另用以下命令运行三个独立 Patroni 容器和三个 etcd 成员，断开原主唯一的网络接口，检查原主先降级、新主接管、写入和认证恢复、原主换卷重建。该场景通过 Patroni 原生选主，与上面的控制器和 Realtime 联合演练分开记录。

```bash
bash scripts/run-ha-acceptance.sh --cache "$work" --partition --report "$work/whole-node-$(date +%s).json"
```

## 三个常驻 Patroni 和三个 Agent 同一次整节点断网

使用前文的 arm64 Docker 镜像与离线依赖。宿主机还需要支持 Ed25519 和 `pkeyutl -rawin` 的 OpenSSL 3。每轮选择新的报告路径。

```bash
make test-ha-whole-node HA_CACHE="$work" HA_REPORT="$work/whole-node-$(date +%s).json"
```

该目标也纳入 `make test-ha-local-faults`。它向本轮的 Docker 内部网络加入三个 etcd 成员、三个数据库节点、独立探针、三个 Realtime 席位及客户端。每个数据库容器内运行一个 Patroni 和一个 provisioner Agent，分别持有独立状态。实验只断开旧主容器的唯一网络，旧主上的数据库、Patroni 和 Agent 一起失去对外连接。宿主机仍通过 Docker 本地观察旧主。

1. A 为主，B 严格同步，C 为第三副本。确认三席 Patroni 进程、Agent 双向 TLS 心跳和独立见证进程均已就绪。在探针容器内启动独立构建的生产 provisioner，使用私有的 `NODE_HA_TAKEOVER_DIR` 加载接管服务。只有生产 `RunResident` 已经固定两台备库和原主租约，才允许注入故障。收到用户事件 11 后记录 A 的刷盘位置，断开 A 的网络。
2. 独立见证检查原容器身份、网络数和本地数据库状态。SQL 不可达时还需确认 postmaster 进程及 PID 文件均已消失。它等待旧租约自然消失，验证 B 的系统标识、时间线、回放位置和事件 11，然后使用本轮独立密钥签名。A 订阅关闭和 B、C 尚未放行也必须通过检查。
3. 独立 Docker 观察进程直接向见证提供签名证据。生产 PowerWitness 通过 mTLS 回答控制器和采样端的独立挑战。控制器核对 etcd 历史、原主租约及同步席位，自动写入一次性预留并发出提升请求。采样端重新验证预留和见证后才重载 Patroni。检查 etcd 预留的创建修订号、修改修订号和内容与一次性票据相符。B 通过生产 `pre_promote` 钩子提升，C 转为同步备库。核对三席原 Patroni 进程未重启，验证新租约与 B 的签名写许可。
4. 客户端经 B 补读事件 15，重新订阅并收到 21。检查用户隔离、C 的五条记录和 Realtime 单活。保持 B 服务，使用新卷重建 A，替换 A 的 Agent 身份。检查三席心跳、A 只读、只有 B 有写入口和会话锁。比对首次与续期许可的签名、签发时间和同一任期的证明。停止原控制器进程，验证 B 仍是数据库主节点，但三席应用入口和现有订阅全部关闭。
5. 清理本轮容器、卷和网络后才生成报告。各阶段 `elapsedMs` 起点为调用 Docker 断网之前，包含观测和验证耗时。`handoffGapMs` 使用同一内核的单调时钟，仅统计旧席关闭到新席取得服务资格的间隔。

该项是单引擎容器验收。三台数据库共享宿主机故障域，三个 etcd 容器持续在线。断网范围为 A 的数据库和 Agent 容器，应用和客户端继续在线以观测故障。见证以独立宿主机进程通过 Docker 检查隔离，验证故障前采样的刷盘位置。生产控制器使用未覆盖源码的二进制，独立完成预留、签发和续期。实验驱动仅编排故障、观察结果和重建旧主。采样端使用生产协议和本地 SQL、Patroni 重载适配，PowerWitness 的设备接口使用实验签名证据。为使新主与 C 在原有 10 秒授权窗口内完成确认，临时集群使用 1 秒 Patroni 循环、3 秒重试、250 毫秒 WAL 重连和 1 秒接收状态反馈。未改变生产默认值。Agent 采用预置身份，Go 构建覆盖层以本地 SQL 和 etcd 观测替换宿主机 Docker 探测及工作区锁。此项不验证 systemd 安装、物理电源隔离或独占磁盘，也不据此推断生产 RTO、RPO。

实机验收范围和机型见[阿里云短时租机清单](ha-aliyun-lab.md)。

### 损坏见证签名后恢复

```bash
make test-ha-invalid-witness HA_CACHE="$work" HA_REPORT="$work/invalid-witness-$(date +%s).json"
```

此目标也包含在 `test-ha-local-faults` 中。每次使用独立临时集群。旧主网络断开、原租约到期且旧主降级后，实验观察进程先翻转 Ed25519 签名的一位，保留原始证据内容。等待见证明确拒绝这个签名，再从同一 etcd 集群读取主键和旧任期的预留键，要求二者均不存在。同时检查 B、C 均为只读副本、没有写许可，Realtime 和 Agent 写入口均未放行。

只有这些断言通过后，观察进程才重新确认隔离和租约空缺，并发布有效签名。控制器不重启，继续执行自动选主、签发、续期、Realtime 重订阅和旧主换卷重建。报告中的计时包括故意延迟有效证据的时间。
