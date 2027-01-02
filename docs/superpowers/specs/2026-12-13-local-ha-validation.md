# 单机兼容、备份恢复与高可用的本机验收

2026-12-13 · [双模式实施路线图](../plans/2026-12-12-supabase-deployment-modes-ha-dr-roadmap.md) · [独立主机和异地验收](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-host-acceptance.md)

**当前可用的安装路径是默认单机，以及开启节点管理与集群预检的 `--mode cluster` 预览。** 预览可管理远端单机项目、准备 HA Server 身份。它不会启动 HA 项目、将已有项目转换为集群、自动提升备库或切换业务。下表把已接入产品的能力与独立实验分开记录。

## 已接入安装器和控制面

| 范围 | 本机核对结果 |
| --- | --- |
| P0 兼容 | 默认无参数模式、保留已有模式、旧 SQLite 升级、服务渲染、异步操作与删除契约均有回归。安装器、Nginx Agent 权限及重启、验收清理保护脚本通过。真实 Compose 回归通过新建、配置更改、失败回滚、函数日志隔离和收集器故障恢复 |
| P1 节点 | [接入流程](../../operations/managed-nodes.md)使用受信身份和凭据代次。三台回环 Agent 经双向 TLS 注册、心跳和探测。断开 C 时 A、B 正常。A 创建项目后端口被占，预检只计 B。既有路由回归覆盖跨主机同端口、失联后另一台继续工作、凭据换代、迟到响应和项目原盘丢失。宿主资源、Docker 与 Nginx 在此测试中使用替身 |
| P2 备份 | 手动与[可选定时基础备份](../../operations/backup-schedule.md)共用任务队列，默认关闭。每分钟最多发起一个自动任务，失败、超时或过期可查 Manager 日志。只读审查核对签名、密文和 WAL 链，保护最近备份、各配置修订、本机恢复点及 WAL 基础备份。未自动删除文件 |
| P2 恢复 | [独立导出及可重启演练库](../../operations/isolated-recovery.md)通过复制后的文件核验，使用空白 Docker 卷，首次读写核验后停库。归档移走后仍能重启。重复执行、回执篡改、错误密钥、根密钥改变、缺段或目标非空均有拒绝测试。启动被拒时保留已发布的恢复卷，支持修复后重新验证 |
| P5–P6 规划 | [Cluster preflight](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md)以已登记 Agent 的当前代次和资源为依据，检查主机与故障域、服务副本、端口、数据库与连接池预算、发布并存、故障余量、复制策略和恢复证据。浏览器使用模拟 API，验证三席位选择、报告、编辑后失效和 390 像素下四个页签无整页横向溢出。单机隐藏入口，API 不提供预检路由 |

### 三节点预留、配置暂存和回滚

管理员显式预留后，三台主机的端口、CPU、内存和磁盘需求在同一 SQLite 事务中生效。复核时按请求、节点身份和凭据代次检查 mTLS 回执，复查仍有效后才提供[数据库预览](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md)。覆盖双连接竞争、失败回滚、重启、过期、凭据变化、旧版节点和迁移来源修订变化。回环集成用例还在 C 已成功检查、Manager 尚未收到回执时释放预留，确认接口返回 404 且不给出预览。

[三节点回环测试](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/apps/manager/internal/httpapi/ha_staging_integration_test.go)使用真实 mTLS、临时 SQLite 与三个独立临时目录，主机资源、Docker 与 Nginx 使用替身。核对每份文件的 SHA-256、席位、数据库参数、写入口与复核预览一致。旧 Agent 在写入前被拦截。C 写入成功但回执丢失时三份文件全部回滚。C 又无法清理时，A、B 已清理，C 保持待重试，预留无法提前释放。分别通过管理员重试和独立数据库连接重新创建的清理任务完成回收。修改 C 的文件后，清理拒绝删除，恢复原内容后重试成功。

用 `make test-ha-stage-linux` 在 Docker Desktop 的 Linux arm64 容器复测。使用已缓存的 `supabase/postgres:17.6.1.136` 提供 Linux 环境，跳过镜像入口，不启动 PostgreSQL。容器断开外部网络，根文件系统只读，使用非特权用户和临时内存盘。两轮文件测试和一次回环节点路由测试均通过，包括 Linux 独占重命名、并发撤销、过期标记、符号链接、硬链接和内容篡改。该测试不访问宿主 Docker 套接字，不验证三台物理主机的网络和持久盘。

存储和编排测试还覆盖两条连接并发更新、提交时资源变化、请求取消、超时中断、重开数据库、到期后端口复用及迟到写入。浏览器使用模拟 API，走通预检、预留、复核、下载、加载、暂存、再次回读文件、首次清理返回 503、重试成功和释放。1360、390 和 320 像素下页面均无横向溢出。宿主机外部操作仍能抢占资源。暂存不会创建集群。

**Recheck files** 通过独立的管理员接口核对仍有效的暂存。文件变更返回 409，未重新写入。并发撤销会使未完成的复核失效。另用编译后的测试程序在首次暂存 47 秒后重做复核和文件组装，确认试验期间保持心跳。管道提前断开或收到无效指令时清理三个 Agent，进程失败退出，不发成功回执。

### 持久分配与配置复核

- [迁移 026](../../../apps/manager/internal/store/migrations/026_ha_allocations.sql)保持原来的三组端口与容量归属。存储测试从 025 旧库升级，推进虚拟时钟 15 分钟零 1 秒，重新打开 SQLite 后验证仍不可抢占，释放后可复用端口。两条连接的重复分配和并发容量竞争、事务中断、凭据换代与配置损坏均有回归。
- [集成流程](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/apps/manager/internal/httpapi/ha_allocations_integration_test.go)拒绝已改动的文件。完整复核后持久分配，C 清理失败时不能提前释放。重新打开数据库、重建路由后重复请求不产生第二份记录。清理 C 后再次重开，原分配仍可通过实时检查。释放后旧尝试不能重放。
- 本次浏览器使用生产构建的界面、临时 Manager 路由、SQLite 和三个回环 mTLS Agent，预先创建一份测试预留。登录后复核、暂存、确认分配、下载、刷新后再次复核、取消释放和确认释放均通过。下载的 JSON 解析后按不可变字段计算 SHA-256，与 Manager 一致。1360、390、320 像素下无整页横向溢出。主机资源和端口使用测试数据，界面未启动 Docker。

### Server 身份与项目密钥

- [存储测试](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/apps/manager/internal/store/ha_servers_test.go)覆盖从 026 升级、双连接同时准备、抢占单机 slug、待发布配置争用域名、提前释放、损坏清单、退役和释放。退役在同一事务内从活动记录清空密文、版本与随机数，历史 SQLite 日志及备份可能保留旧密文。
- [回环集成测试](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/apps/manager/internal/httpapi/ha_servers_integration_test.go)阻断 C 的构建信息查询时无法准备。已提交后即使 C 不可用也能取回原清单，但实时复核失败。单机查找、启动和删除这些 ID 均返回 404。检查临时数据库及现有日志文件和 HTTP 回包，未发现生成的 13 项凭据明文。更换用于核验的主密钥后复核和重试均返回 503。重新打开 SQLite 并恢复正确主密钥后，密文及解密结果与原件相同。
- 浏览器用实际构建、临时 Manager 及三台回环 Agent 完成准备、复核、刷新、下载、取消退役、确认退役与释放。独立计算下载清单摘要并与页面对照。1360、390 和 320 像素宽度下页面无横向溢出。前端 46 个测试文件共 477 项通过，含 36 项 HA 测试。类型检查、构建及 lint 通过。

## 从三份暂存文件到隔离数据库

[引导演练](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-lab.md#从三台临时-agent-的暂存文件引导)只用临时控制面和测试地址。Manager 会话、HTTP 路由、SQLite、mTLS、文件核验和本机 Docker 容器均实际运行，三台 Agent 的主机资源与端口为模拟值。测试控制进程从三个本机临时目录读取原件，用可信预留逐字节重算，实验脚本另与内置方案比对。每次启动前均再次回读。正式产品没有从操作页面启动集群的接口。

- [初次验收](../../../tests/ha/evidence/staged/2026-12-13-bootstrap.json)在 A 的种子库初始化后中断，清理完本次容器、卷和网络，再沿用同一次暂存和同一 scope 在空卷引导。新库系统标识与已中断的种子不同，三台成员系统标识一致。共 9 个独立命名卷。严格同步模式下，A 入口提交一笔，B 入口和两台备库均能读到。
- [原卷重启复测](../../../tests/ha/evidence/staged/2026-12-13-replica-restart.json)再次验证中断与重试。停止非同步备库 C，B 继续承担同步确认，第二笔经入口 B 提交。C 使用相同容器、原数据卷和配置卷启动后追平。两条写入口和两台备库对账均为两笔，主库始终为 A。两次提交耗时分别为 53 和 38 毫秒。两轮均已清理并释放暂存。38.961 秒为第二轮含故障注入及重试的实验时长，不是业务 RTO。
- 以上用例只有合成 SQL 探针。种子库在 GoTrue 运行前未从模拟 JWT 读到用户身份，应用身份核验需单独运行含 GoTrue 迁移的实验。不能据此判断生产吞吐、跨故障域一致性、持久卷断电恢复或已有实例迁移安全。

[使用持久分配的复测](../../../tests/ha/evidence/staged/2026-12-13-allocated-bootstrap.json)在三份临时文件删除、数据库重开后读取配置。中断种子、回收本轮资源、同一分配重试后确认九个卷和严格同步。C 离线期间第二笔写入成功，原卷接回后追平。两次探针提交分别耗时 41 和 38 毫秒。34.315 秒为包含故障和重试的实验时长。验证结束后释放临时控制面内的分配，核对实验标签下无剩余容器、网络或卷。

[加入 Server 身份和密钥的复测](../../../tests/ha/evidence/staged/2026-12-13-allocated-server.json)由第一代清单核对持久分配并选取数据库配置。启动前逐次复核，包含初始化中断、清理、重试与备库原卷重启共 41.044 秒。双入口两笔探针分别耗时 53 和 44 毫秒。实验使用独立合成凭据，未将项目密钥交给 Docker 或 Agent。确认退役前无法释放、退役后原密钥不可读，释放后归还资源。

## 仅用于本机实验的结论

| 实验 | 结果 | 判读限制 |
| --- | --- | --- |
| [基础备份与 WAL](../../operations/wal-recovery.md) | 两版 PostgreSQL 17 均完成按时间和 LSN 的回放。4 个并发写入端，源库移除后每版核对 80,000 行。覆盖仓库中断、空间耗尽、篡改、归档追赶和槽失效 | 仅同一时间线的已关闭段。无法据此保证长期高写入或异地恢复窗口 |
| [本机恢复点](../../operations/local-recovery-points.md) | 两版镜像均验证对象目录与字节、扩展属性、函数回滚和身份核验。加密副本到独立库首次停库分别为 4,938 和 4,713 毫秒 | 一个 22 字节对象和一个带历史版本的函数。macOS 不支持 Linux 绑定挂载扩展属性时使用临时 Linux 文件系统传送字节和属性。恢复库没有业务网络 |
| [一主两备](2026-12-13-ha-lab-validation.md) | PostgreSQL 17、Patroni、三成员 etcd、双 Envoy 写入口，独立于 Manager 运行。策略复测中计划切换至新写入为 54.689 秒，硬停主库后约 24.645 秒观察到选主，60.827 秒恢复写入及旧令牌权限。失去多数后三个节点和两个入口都无法写入，恢复后 11 个确认 ID 全部在库 | 同一 Docker Engine 的进程级故障。测试人为暂停并恢复备库回放。耗时含主动等待，未统计约定稳定窗口，不能作为生产 RTO 或 RPO |
| [应用副本](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/replica-lab.md) | 双入口、三份 PostgREST、双 Auth、双 Storage 和两份函数。五轮各 400 笔，确认记录逐项对账无缺失或重复。最终一轮实测合计 48 次重试，整组应用退出窗口 P99 为 826 毫秒 | 8 个并发客户端，单笔包含写入和读回。重试期间发生短暂错误，未在同一窗口同时故障切换数据库。共享本机卷没有跨主机冗余 |
| [连接池与实时订阅](../../../tests/replicas/evidence/2026-12-13-sessions.json) | 两个 Supavisor 实例均通过会话与事务协议检查。停止 A 池和旧 Realtime，B 池继续写入。新实例用原用户 JWT 重新订阅，经 PostgREST 补查中断期内的记录，并验证另一用户不可见 | 单活替换由测试驱动。应用主动补查，非无缝事件重放。数据库未同时切主 |
| [连接池与主库硬停联动](../../../tests/replicas/evidence/2026-12-13-session-failover.json) | 两条在途只读事务失败。两份 Supavisor 的会话和事务端口重新连接到 B。原 Realtime 容器退出，经脚本重启后用原令牌重新订阅，补读 ID 15，收到 ID 21。两名用户的权限核对通过，三库均保留五条预期记录 | Realtime 退出后首次就绪等待超时，复测明确重启该容器。含暂停回放、重克隆和重新订阅在内，验证耗时 60.493 秒。没有证明 WebSocket 自动重连 |

[已有 Supavisor 租户的复测](../../../tests/replicas/evidence/2026-12-13-tenant-failover.json)确认，改环境变量重跑 v0.8.0 模板后，持久化的数据库地址仍直连 A。在实验池启动前单独更新地址并保留原租户身份后，两个池的四条连接路径都通过统一入口连到新主 B。该迁移只在隔离租户中运行。

### 旧主断网和独立单机副本

首次断网时，在新主可写前只观察到旧主拒绝 SQL，未能确认其已停止或转为只读。该轮未通过。[扩展复测](../../../tests/ha/evidence/2026-12-13-partition-standalone.json)将租约从 20 秒调至 30 秒，严格同步模式下将 `primary_stop_timeout` 设为 3 秒。第 20.613 秒确认旧主 PostgreSQL 已停止，第 34.323 秒观察到新主持有租约且可写，第 35.626 秒确认新提交和两名用户的原令牌权限。这些参数仅用于本机实验。单入口掉线时，GoTrue 通过两个 Envoy 共用的内部服务名恢复连接。

物理复制与逻辑消费需分别核对。硬停切换后 `pgoutput` 重放了已消费的键 8，消费端需要去重。最终重克隆的 C 已物理追平，采样时仅能确认 A 的逻辑槽已就绪。从新主独立复制、校验、断网启动 PostgreSQL 并完成读写核对共用 4.503 秒。副本保留全部 13 个确认键、两名用户、系统标识和根密钥，新增写入未影响源集群。这里只验证了数据库单独运行，整实例迁移仍待实现。

### 64 并发下的突发故障与计划维护

- [无固定间隔的 15,000 笔操作](../../../tests/replicas/evidence/2026-12-13-peak.json)均成功对账。稳态约 2,506 笔/秒。整组应用突然退出的窗口约 992 笔/秒，P99 为 1,344 毫秒。两个故障窗口合计 472 次重试，208 次已存在记录经读回确认。短时采样不代表可持续容量。
- [逐台排空的 24,000 笔操作](../../../tests/replicas/evidence/2026-12-13-rolling.json)全部确认，零重试。双入口停止向目标副本分流、无在途数据库工作后重启，重新接入后再维护下一个副本。每客户端有 60 毫秒发送间隔，三轮 P99 为 50、82、95 毫秒。入口与应用故障期间的详细证据见[实验手册](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/replica-lab.md)。

### 共用配置渲染器复测

[新渲染器的联动记录](../../../tests/replicas/evidence/2026-12-13-rendered-failover.json)从一开始就按严格同步引导，首次测试在连接池启动期间中止。复测等待迁移命令完全退出后再校验健康。第 35.863 秒观察到 B 接管，第 38.059 秒确认新写入和旧令牌。两个 Supavisor 的四条路径都切换到 B，实验脚本重启已退出的 Realtime 后，三库均含预期五条记录。含故障准备、旧主重克隆与补读验证共 65.677 秒。上述配置使用每轮随机 scope、私有网络与本机固定版本镜像，不含真实域名与托管 TLS。

[异步引导再改为严格同步的复测](../../../tests/ha/evidence/2026-12-13-rendered-standalone.json)中，计划切换后 31.935 秒确认写入，硬停后 42.143 秒确认新提交及权限。失去多数时五条路径均拒写。断网后 20.474 秒确认旧主停止，34.884 秒观察到新主可写，36.224 秒确认新写入及权限。断网单机副本保留两名用户和全部 13 个确认键。离线测试会按两份报告中的 scope 和复制策略重新渲染并比对摘要。

共用渲染器的配置卷与 etcd 卷改用计划中的名称后，补跑[已有租户与主库硬停回归](../../../tests/replicas/evidence/2026-12-13-bootstrap-regression.json)。本轮与暂存引导演练分别运行。第 36.145 秒观察到 B 接管，41.972 秒确认写入和身份校验。两条在途事务中断，Realtime 退出后由实验脚本重启原容器并完成订阅补读。65.097 秒时确认 A 已重克隆为备库，三台均有全部五个确认键。现有租户身份保留，重复更新未改变租户。该结果不代表安装器已接管应用恢复。

## 单机模拟整席掉线

[复现命令](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-lab.md#单机模拟整席掉线)和[脱敏报告](../../../tests/ha/evidence/dcs/2026-12-13-dcs-tls.json)对应同一台 arm64 Docker 引擎。测试使用临时控制面、三个回环 Agent、三份独立 PostgreSQL 数据和两个 Envoy 写入口。etcd 使用独立根证书验证客户端和成员。实验全程包含种子中断、重试与故障恢复，共 156.303 秒。

- 首次引导时三台 etcd 的健康端点均通过，但网关使用服务端身份回连时被拒绝，Patroni 无法获取成员。增加独立网关客户端证书，并在初始化前要求三台通过 v3 查询且同意当前任期与主节点。确认三台均拒绝明文、缺客户端证书、错误服务名和错误成员凭据。
- 停止当前 etcd 主节点 A 后，B 在下一任期当选。第 3.398 秒通过 PostgreSQL 写入口确认提交。A 持续离线超过 30 秒租约后，另一写入口仍可提交。该步骤没有更换 PostgreSQL 主库。
- 恢复三票后同时停止 A 席的 PostgreSQL、etcd 和 Envoy。第 35.306 秒观察到 B 持有写锁、C 同步且剩余入口正确路由。第 35.428 秒通过 B 的阶段探针提交。时间线从 2 升为 3。保留 A 原数据和配置卷隔离，新建两卷，从 B 重克隆 A 并确认其只读。
- 六路客户端共确认 54 笔，重试 336 次。单客户端最长相邻确认间隔 35.356 秒，含重试的逻辑操作 P95 为 35.198 秒，P99 为 35.206 秒。每路一次只发一笔，样本覆盖故障窗口。未出现需凭原键读回的丢回执情形，该路径有独立模拟测试。该样本不用于估算峰值容量。
- 随后同时停止 B、C 的 etcd。第 14.823 秒观察到写主降级，观察至第 33.834 秒，三台数据库及两个写入口均拒写。仲裁恢复后，原三名成员身份不变，B 继续作为写主。三份数据库和两个入口上的 54 笔并发写入与七笔独立探针全部一致。
- 该实验验证容器停止和重建。实际主机断电、共享网络或磁盘故障、证书轮换及吊销、异地恢复仍需[独立验收](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-host-acceptance.md)。安装器的正式 HA 创建与切流保持关闭。

## 同一次故障对比重试策略

[重连对照演练](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-lab.md#同一次故障对比重试策略)独立重跑两次。每轮六路固定间隔、六路共享退避同时经历 A 席掉线。自发出停止命令起计时，确认 A 的三个容器退出后才发起且返回新记录的请求用于统计恢复时间。上轮六路 336 次重试的样本仅作历史记录。

| 报告 | 策略 | 确认笔数 | 重试 | 滑动一秒重试峰值 | 尝试/笔 | 首路 / 六路全部恢复（秒） |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| [第一轮](../../../tests/ha/evidence/dcs/2026-12-13-reconnect.json) | 固定 350 毫秒 | 51 | 386 | 18 | 8.569 | 34.941 / 34.956 |
| 第一轮 | 协调退避 | 44 | 29 | 6 | 1.659 | 35.670 / 35.940 |
| [第二轮](../../../tests/ha/evidence/dcs/2026-12-13-reconnect-repeat.json) | 固定 350 毫秒 | 54 | 378 | 18 | 8.000 | 35.523 / 35.536 |
| 第二轮 | 协调退避 | 42 | 30 | 6 | 1.714 | 36.748 / 36.954 |

- 同轮内协调组分别少重试 92.5% 和 92.1%，六路全部恢复分别晚 0.984 秒和 1.418 秒。两组共用结束条件，协调组完成的逻辑写入也较少。共享退避可减少重复请求，需要权衡恢复延迟。此对照通过 Envoy 访问 PostgreSQL，不经过 Supavisor，协调范围只覆盖单个实验进程。
- 两轮分别确认 95、96 笔并发记录。每轮另有七笔阶段探针。B 接管，A 从新卷重建为备库。随后丢失多数票时三台数据库及两个写入口均拒写。恢复后按主键、次序和内容核对全部并发写入，实验资源已回收。
- [独立的 HTTP 演练](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/replica-lab.md#写入结果不确定时先查原键)使用 64 并发和在线数据库，五个窗口共确认 15,000 笔。整组应用掉线时的 158 次提交失败中，8 笔用原键查回，实际重发 150 次。另有 243 次读取失败只重试读取。该客户端没有接入已安装的项目。
- 随后[滚动排空复测](../../../tests/replicas/evidence/reconnect/2026-12-13-rolling.json)逐一重启三个 PostgREST 实例。64 并发，每路间隔至少 60 毫秒。24,000 笔全部确认，每笔一次提交和一次读取，零重试。
- [重连预算](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#重连预算)已接入集群预检。浏览器使用生产构建、临时 Manager、SQLite 和三个回环 mTLS Agent。示例配置下，后端峰值 211，预留 15，估算 15 批。失去任意一个域后客户端容量 200，峰值 132，可重叠 68，估算两批。旧连接比例从 0% 到 100% 时，同时接入全部新连接前的排空建议从 0 变为 64。滑块未发送请求，1360、390、320 像素宽度下无整页横向溢出。节点资源为测试数据，未据此验证实际连接容量。

## Manager 下发 etcd 和 PostgreSQL 证书

[证书面板](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#下发-etcd-证书)接入真实管理接口。仅使用临时目录、SQLite、回环 mTLS Agent 及无外网 Linux 测试容器。本轮未执行独立主机、性能或异地验收。

- [管理端集成测试](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/apps/manager/internal/httpapi/ha_trust_integration_test.go)在三台临时 Agent 上下发并读回每席 14 份文件（原有 11 份和独立的 3 份 PostgreSQL 文件）。模拟旧版 Agent、C 席写入成功后丢回执、C 席移除失败和 Manager 重启。未完成清理时阻止退役与重新签发，恢复后可继续清理。重复安装复核同一组摘要，篡改文件后拒绝复核。管理 API 响应、SQLite 及其 WAL 或回滚日志中未检出文件内容或其 Base64 编码。
- [节点文件测试](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/internal/hatruststore/store_test.go)覆盖过期、并发、乱序移除与文件归属校验。[管理端清理测试](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/apps/manager/internal/hapreflight/trust_test.go)覆盖中断分发与到期任务。界面测试使用模拟 API。
- 旧版 11 文件摘要与清理流程保持兼容。跨机证书轮换和吊销仍待接入。

## 节点工作目录与配置引导

- [管理接口测试](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/apps/manager/internal/httpapi/ha_workspace_integration_test.go)使用三个回环 mTLS Agent 和 SQLite。覆盖 C 发布后丢回执、部分清理后重启、重复准备及复核。在 C 放入模拟 `PG_VERSION` 文件后，已就绪操作的清理被拒绝，A 和 B 仍完整保留。
- [工作目录引导](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-lab.md#从节点工作目录引导)直接使用三台临时 Agent 生成并回读的配置。首次初始化后中断，在全新临时卷上重试成功。A 为写主，B 为同步备库。经第一个入口提交后停掉 C，经第二个入口再提交一条。C 用原卷重启，系统标识不变，两条记录均可读。共使用九个独立卷，实验资源已清理。详见[报告](../../../tests/ha/evidence/staged/2026-12-13-allocated-workspace.json)。
- 此次容器使用独立实验凭据，没有使用业务密钥或挂载真实节点数据。工作目录面板通过组件测试。跨机网络、服务身份与目录权限、真实证书挂载及在线切换仍按[实机清单](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-host-acceptance.md)单独验收。

## 集群应用与统一写入口

- [配置检查工具](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#本地检查应用配置)读取示例分配及启动清单。三席各生成九个服务，已通过本地 Compose 配置解析及代次撤销。测试拒绝错误代次、端口漂移、清单变动、重复键和退役记录。检查过程中未启动服务。
- [渲染测试](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/apps/provisioner/internal/render/cluster_test.go)检查数据库连接、会话池租户和宿主机环境覆盖。单机渲染基线保持不变。[管理 SQL 测试](../../../apps/provisioner/internal/compose/ha_runner_test.go)使用模拟执行器，尚未经过实际跨机写入口。
- 隔离的 PostgreSQL 17 与 Supavisor 2.9.5 容器完成租户创建、重复初始化、变更地址与回退。缺少排空确认、旧地址或 UUID 不匹配时拒绝变更。测试在同一隔离环境更换回环地址，未执行真实流量迁移或性能测试。可在已有镜像的环境中复现。

```bash
HA_RENDER_COMPOSE_TEST=1 go test -race ./apps/provisioner/internal/render ./apps/provisioner/cmd/ha-app-check
HA_POOLER_LAB=1 go test -count=1 -tags=integration -run TestIsolatedTenant ./apps/provisioner/internal/hapooler
```

## Agent 直接运行三成员 etcd

按[运行手册](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#启停三成员-etcd)使用本地 arm64 镜像、临时 SQLite、三台回环 mTLS Agent 和 Docker 内部网络。Agent 直接挂载测试签发的证书及专属数据目录。实际执行两次启动、在线复核、重复启动、停止与重复停止，确认重启后仍有三份持久数据。首次联调发现原 2.5 秒超时不足以等待成员移交，已为 etcd 路由单独设置 20 秒上限。

最终[集成测试](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/apps/manager/internal/httpapi/ha_dcs_integration_test.go)用 31.23 秒完成。模拟 C 拒绝停止后，Manager 重启仍能区分 A、B 已停止和 C 未确认，恢复连接后仅重试 C。停止后非空目录清理被拒绝。临时容器、网络、测试镜像均已清理。此次仅覆盖单机 Docker，未启动业务服务、压测或跨机验收。

## A 席离线初始化

本机 Docker 上使用三成员 etcd、回环双向 TLS Agent 和真实 Supabase PostgreSQL 17 镜像。[联调测试](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/apps/manager/internal/httpapi/ha_seed_integration_test.go)拦截 A 席首次成功回执，Manager 返回 502，重新打开后仍为 `initializing`。重试从原卷只读确认并返回 201。重复调用及 etcd 重启后复核均返回 200，系统标识不变，含凭据的初始化请求总计一次。

真实 PostgreSQL 17 使用独立服务端证书。初始化脚本检查当前 SQL 会话的 `pg_stat_ssl`，再通过独立复制账号执行 `IDENTIFY_SYSTEM`，核对同一系统标识。明文 SQL、明文复制及误用管理员密码的复制请求均被拒绝。该检查仅在禁用网络的容器内使用回环地址。

[卷测试](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/internal/hapgseed/live_test.go)移走配置卷完成标记，确认拒绝覆盖。复现命令见[操作手册](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#离线初始化-postgresql-17)。上述测试未进行跨主机复制、在线切换或负载测量。

## A 席 Patroni 接管

[本机联调](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/apps/manager/internal/httpapi/ha_primary_integration_test.go)在同一个 Docker 引擎上启动三成员 etcd 和一台 PostgreSQL 17。A 席从原卷启动，Patroni 4.1.0 取得领导权。管理端通过回环 REST 和 PostgreSQL TLS 核对角色及系统标识。Manager 重新打开后复核运行记录，重复启动仍返回同一操作，运行中停止 etcd 返回 409。正常停机后只读核对原卷。重启 etcd 后再次接管，数据库标识未变。

- 修正 Docker Desktop 对绑定目录的路径转换，并让 Patroni 本机复制探测使用受 SCRAM 保护的 Unix 套接字。跨节点复制仍要求独立证书与 TLS。
- Go 竞态测试覆盖 59 个包，前端 HA 功能测试通过 73 项。一次并行回归期间系统盘空间耗尽，Docker 引擎停止，停机请求返回 503，etcd 停止请求返回 409。恢复后只回收对应测试资源，再用工作盘单独复测。
- [离线构建和复现步骤](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#运行-a-席-patroni)限于当前固定的 arm64 依赖。单主阶段未创建 B、C 备库，也未测试故障切换或业务入口。不能据此确认严格同步提交、吞吐量或多机容灾。

## 通过 Manager 克隆 B、C 并检查 WAL 回放

[隔离联调](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/apps/manager/internal/httpapi/ha_standby_integration_test.go)使用临时 Manager、三个回环 Agent、三个 etcd 成员、一个主库和两个独立数据卷组中的备库。首次执行物理克隆，第二轮重启 etcd 和 A 后复用 B、C 原卷。每轮都在两台备库启动后向 A 提交新记录，从 B、C 分别读回该记录，核对两条 TLS 复制连接及三席根密钥摘要一致。Manager 重新打开后仍能复核两台备库。备库未停时停止主库返回 409。

单次暂停会被 Patroni 的下一次检查自动恢复，因此[回放测试](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#克隆和管理-bc-备库)在隔离 C 席限时维持暂停。接收线程仍处于 streaming 时，管理端拒绝确认暂停回放的备库，恢复后可通过复核。该场景不模拟断网、永久丢盘或主库故障。自动提升和应用切流仍关闭。

两轮容器联调用时共 134.73 秒。全量 Go 竞态测试 59 个包、前端 53 个文件共 520 项通过，其中 HA 测试为 11 个文件、79 项。安装脚本覆盖独立启用、沿用已保存镜像、禁用与不兼容镜像拒绝。实机验收在[独立主机清单](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-host-acceptance.md)中单列。

## 通过 Manager 计划切换并回到 A

[操作和复现步骤](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#计划切换和回切)使用同一 Docker Engine、三个独立 etcd 成员、三个回环 Agent 和三份 PostgreSQL 17 数据卷。Manager 持有各次操作记录，Patroni 通过私网 HTTPS 获取同伴状态，管理变更只允许容器内回环访问。

- [常规切换](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/apps/manager/internal/httpapi/ha_switch_integration_test.go)依次完成 A → B → A 和 A → C → A。每次交接后重新打开 Manager，从写端点接口取得实际席位，在该席容器内提交唯一标记，核对两条 TLS 复制流以及两台只读备库上的同一标记。B 或 C 为主时，停止任一原备库的请求均返回 409。最后有序停机，离线复核原卷。含引导、暂停回放和两轮启停共 248.22 秒。
- [增加丢回执的复测](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/apps/manager/internal/httpapi/ha_staging_integration_test.go)在 C 已执行候选资格变更后丢弃回执，Manager 返回 503。重开 Manager 后，写端点查询和停止备库均返回 409。确认 A 仍为主库后成功撤销，再切到 C。回切时 A 已接管，模拟丢失 C 的禁选回执，撤销被拒绝。重试原目标 A 成功，实际写入在 B、C 均可见。含上述常规步骤共 292.32 秒。实验结束后核对了临时资源清理。
- 此轮全量 Go 竞态测试通过 59 个包。前端 54 个测试文件共 527 项通过，类型检查、生产构建、Go 静态检查和 Linux amd64、arm64 双端编译均通过。
- 两个时长均为完整测试用时。写入探针使用容器内数据库连接，未测业务入口切流、不中断写入、自动故障恢复或跨机可用性。[H1i](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-host-acceptance.md)保留独立主机验收。

## 通过 Manager 管理两个私网写入口

[双入口测试](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/apps/manager/internal/httpapi/ha_writer_integration_test.go)使用临时 Manager、三个回环 Agent、三成员 etcd、一主两备和两个真实 Envoy v1.39.6 容器。代理运行在同一 Docker Engine 的内部网络中，不发布宿主机端口。选择 `writer-a:5432` 和 `writer-b:5432` 后，从 C 使用 `authenticator` 分别按入口名称执行 TLS 完整校验。仅在临时数据库为标记表授予插入权限。

- 计划切换和回切共两轮，完整测试用时 332.03 秒。A → B → A、A → C → A 每次交接前后，两个固定入口都能提交各自的标记，另外两席都能读到。每轮启动后重开 Manager 复核代理身份，停止备库返回 409。第二轮还覆盖交接前后回执丢失。
- 独立启停与权限撤销测试用时 187.73 秒。启动前配置三席的私网 SQL 访问，启动时检查三台数据库的 TLS 连接及读写模式。通过管理接口移除一个代理后，另一个仍能写入，两台备库均已回放。关闭选项、使用原卷重启后，三席均由 PostgreSQL 访问规则明确拒绝私网 `authenticator` 连接，物理复制仍正常。
- [代理专项测试](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/internal/hawriter/live_test.go)使用真实 Envoy 和模拟上游。相同 CA 签发但主机名错误的证书未通过健康检查。原主失去健康状态后既有 TCP 连接关闭，期间无合格成员时未向其他节点转发，新的健康主库可接收新连接。

本轮还通过 60 个包的 Go 竞态测试、前端 55 个文件共 533 项测试、类型检查、生产构建、节点安装脚本测试、Go 静态检查和 Linux amd64、arm64 编译。两个时长均包含引导、停机和清理。实验结束后已核对临时资源清理。[复现步骤](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#私网双写入口)和[跨机验收 H1j](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-host-acceptance.md)分开记录。尚未确认跨机网络、外部业务连接池、应用自动重连或实际恢复时间。

## 多副本配置、租户核对和多入口连接

- [多副本检查](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/apps/provisioner/cmd/ha-app-check/replicas_test.go)按 A、B、C 分别 3、1、2 个副本生成 PostgREST 和 Functions 的 Compose 配置，并实际创建每种服务各 6 个容器，逐席核对后清理。设置 `HA_APP_COMPOSE_TEST=1 HA_APP_CREATE_TEST=1` 运行 `go test -count=1 ./apps/provisioner/cmd/ha-app-check` 可复现。只检查创建和挂载，未启动业务进程或测量分流。
- [Supavisor 只读检查](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/apps/provisioner/internal/hapooler/live_test.go)使用 PostgreSQL 17 与 Supavisor 2.9.5，在切换前、切换后及回退后核对租户。拒绝错误 UUID、错误数据库、错误地址和默认只读会话。检查前后租户行 xmin 不变。脚本只启动 Postgrex，未接入自动排空和外部 TLS。
- [多入口检查](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/apps/manager/internal/httpapi/ha_writer_integration_test.go)移除第一个代理后，管理端拒绝确认完整代理组。客户端以已知双主机列表和 `target_session_attrs=read-write` 建立新连接，自动选择第二个代理。新事务标记在两台备库均可见。重启关闭选项后，三席均拒绝私网 SQL。完整测试共 213.52 秒。该场景未验证在途事务自动重试。
- [切换前检查](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/internal/hapgprimary/switch.py)要求三席身份及时间线一致、两个预期复制发送进程均以 TLS 流复制、目标已追平交接点，并在提交前再次确认原主仍持有领导权。该检查针对当前一主两备实验布局，额外复制发送进程也会阻止切换。
- A → B → A 和 A → C → A 两轮联调通过，每次切换后均验证完整入口列表、实际写入和双备回放。包含回执丢失、撤销和重试在内，完整测试用时 405.16 秒。全量 Go 竞态测试通过 60 个包。前端初次并行测试有一项登录设置测试超时，使用两个工作进程重跑后 55 个文件共 534 项全部通过。

## PostgREST 与 Functions 实际运行

[隔离运行](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#运行应用副本实验)在同一 Docker Engine 上顺序验证三席。运行 `HA_APP_LIVE_TEST=1 go test -count=1 -v -run '^TestStageSeatReplicas$' ./apps/provisioner/cmd/ha-app-check`，按 3、1、2 分布实际启动两类服务各 6 个副本。逐个验证 PostgREST 根路径与测试函数的健康路径，核对 DNS 和容器 IP 后由客户端轮询两轮。A、C 各停止一个 PostgREST 副本，检查检测到异常，恢复后两类服务的容器 ID 均保持不变，重新核对健康与轮询结果。含清理用时 35.39 秒。另用默认三席各一个副本的清单运行 `--live` 成功。报告中 `servicesBySeat` 为配置清单，`startedServices` 为实际运行的应用服务。

本轮使用临时 PostgreSQL 与测试函数，不涉及真实项目密钥、网关均衡策略、实际用户函数或跨机自动恢复。

## 私网 HTTP 网关故障摘除与恢复

[网关联调](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#验证私网-http-网关分流)使用 Envoy v1.39.6 和真实 PostgREST、Edge Runtime，在同一 Docker Engine 依次验证 A、B、C 三席。复现命令为 `HA_APP_LIVE_TEST=1 HA_APP_GATEWAY_TEST=1 go test -count=1 -v -run '^TestStageSeatReplicas$' ./apps/provisioner/cmd/ha-app-check`。三席按 3、1、2 分布，完整运行用时 75.91 秒，包含启停与清理。

每席分别检查初始状态、停止 REST、恢复 REST、暂停 Functions、恢复 Functions。固定入口连续两轮覆盖各存活上游。B 席的单副本不可用时对应路径返回 503，另一服务仍返回 200。未知路径返回 404。恢复后应用容器 ID 未变。测试允许故障后短暂收敛，未测量业务流量丢失、跨主机切流或生产网关的鉴权能力。

## Manager 托管私网应用

[应用联调](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/apps/manager/internal/httpapi/ha_app_integration_test.go)在本机三个 mTLS Agent 和隔离 Docker 私网中运行。通过 Manager 启动后重开管理端，核对应用记录未变，尝试删除两个写代理均得到 409。使用数据库 B 容器中的独立 HTTP 客户端读取临时标记表，另查 Edge 的 `/health`。仅测试库向 anon 授予该表的 SELECT 权限。

- 按[运行说明](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#托管私网应用副本)开启 `HA_APP_TEST=1`。计划切换场景分别在 C 席和 A 席启动应用。A → B → A 各次切换后，C 席均能读到新的提交。A → C → A 各次切换后，A 席也能读到新标记。完整场景通过，用时 481.24 秒。
- 关闭计划切换的场景中，C 席各启动两个 PostgREST 和 Edge 副本。四个副本逐个通过检查。先停应用，再移除一个写代理，另一代理仍可提交，且两个备库均回放成功。关闭写代理支持并重启数据库后，三个成员均拒绝私网 SQL。完整场景通过，用时 268.57 秒。
- 另用 `HA_APPS_LIVE=1 go test -tags=integration -count=1 ./internal/haapps -run TestLiveApps` 验证仅第二个写入口可用时的连接和重复启停。
- 以上使用专用私网容器。没有部署用户函数、对外开放 HTTP 或测量切换期间的请求成功率。实机项目见 [H1k](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-host-acceptance.md)。

## 网关、单文件函数和连接池维护

以下命令在仓库根目录运行，使用本地 Docker 镜像和隔离数据。

```sh
HA_APP_GATEWAY_LIVE=1 go test -tags=integration -race -count=1 ./internal/haappgateway
HA_APPS_GATEWAY_LIVE=1 HA_APPS_LIVE=1 go test -tags=integration -count=1 -run TestLiveApps ./internal/haapps
HA_POOLER_LAB=1 go test -tags=integration -count=1 ./apps/provisioner/internal/hapooler
```

- 真实 Envoy 转发到 A/C 两席的模拟后端，三台 REST 和两台 Edge 副本覆盖轮询、健康剔除、单服务全部异常时的 503、恢复及未知路径 404。
- 真实 Envoy、PostgREST、PostgreSQL 和 Edge Runtime 在同一隔离网络内完成 REST 请求、健康检查与单文件 echo 函数的 POST 请求。源文件删除后仍能按原版本清理。该测试直接选择运行时版本，未走 Manager 上传。
- PostgreSQL 17 和 Supavisor 2.9.5 完成租户迁移、提交回执丢失后恢复及反向迁移。入口隔离、客户端数量和副本启停由测试控制器提供，尚未验证真实排空。

## 托管网关生命周期

- 运行 `HA_APP_GATEWAY_LIVE=1 go test -race -tags=integration -count=1 -run TestLiveManagedGateway -v ./internal/haappgateway`。真实 Envoy 对接模拟上游，覆盖重复启停、健康剔除、恢复和清理。
- 按[托管网关说明](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#托管私网-http-网关)运行 `TestAllocatedBootstrapFixture`，设置 `HA_GATEWAY_TEST=1 HA_APP_TEST=1 HA_PG_SWITCH_TEST=0` 并提供本机构建的数据库、etcd 和代理镜像。Manager 通过三个回环 Agent 在独立私网启动一主两备和两条写代理，C 席各启动两个 REST 与 Edge 副本，并在同席启动 Envoy。重开 Manager 后，删除应用返回 409。B 席通过托管网关读到实际测试表标记，Edge 健康入口返回 ok。网关重复停止后应用可以删除，单条写代理仍能提交并在两备回放。
- 工作目录测试覆盖启动和停止回执丢失、重复清理、旧操作重放和远端副本变更。Web 验证旧版 Manager 兼容、网关状态读取失败和清理重试。跨机验收单列 [H1l](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-host-acceptance.md)。本轮没有测试网关运行期间的计划切主。

## 托管函数发布与回滚

按[私网函数版本管理](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#私网函数版本管理)设置 `HA_FUNCTION_TEST=1 HA_GATEWAY_TEST=1 HA_APP_TEST=1 HA_PG_SWITCH_TEST=0`，并沿用私网代理与数据库镜像运行 [TestAllocatedBootstrapFixture](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/apps/manager/internal/httpapi/ha_functions_integration_test.go)。本机三个回环 Agent 共用隔离 Docker 私网。

- 经 Manager 上传同名 echo 的两个版本，各重复一次，列表中只保留两条元数据。选择新版，拒绝使用过期摘要停用，重开 Manager 后选择未变。
- 在 C 席启动两个 Edge 和两个 REST 副本及托管网关。从 B 席经网关和两个 Edge 地址分别 POST，三处都返回新版标记及请求内容。应用运行中尝试回滚得到 409。
- 停网关和应用后选择旧版，重启应用与网关。三处都返回旧版标记及请求内容。随后有序停机并停用该函数。该实验没有测量发布中断时间或测试生产 JWT。
- 单测另覆盖加密信封绑定、错误输入、CSRF、选择冲突、版本配额、应用启动时的并发变更和停止回执丢失。节点侧测试验证源码缺失时复核失败但仍可清理容器。真实多机见 [H1m](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-host-acceptance.md)。

## 多席私网网关

按[托管私网 HTTP 网关](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md#托管私网-http-网关)配置数据库与代理镜像，设置 `HA_DUAL_GATEWAY_TEST=1 HA_GATEWAY_TEST=1 HA_APP_TEST=1 HA_PG_SWITCH_TEST=0 HA_FUNCTION_TEST=0`，运行 `TestAllocatedBootstrapFixture`。本轮三台回环 Agent 共用一台 Docker Desktop。另用 `HA_APP_GATEWAY_LIVE=1 go test -tags=integration -race -count=1 ./internal/haappgateway` 测试共享 DNS 地址集合和旧版单网关兼容。

- [双网关联调](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/apps/manager/internal/httpapi/ha_dual_gateway_integration_test.go)在 A、C 启动应用及独立网关，重开 Manager 后从 B 分别通过两个入口读取临时表和 Edge 健康路径。
- 直接停止 A 网关容器。A 的独立复核失败，C 的复核成功。通过 C 独立地址和共享地址发起的新请求均可访问两条路由。确认清理 A 后，C 仍阻止删除任一应用。重新创建 A 后两个独立地址均可用。
- 批量复核另用 Manager 单元测试和 Web 模拟响应验证部分失败及记录变更。未模拟主机掉电、网络分区、DNS 缓存超时和存量连接迁移。跨机验证见 [H1n](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-host-acceptance.md)。

## 并行批次：网关排空、函数鉴权和历史管理

[并行实施计划](../plans/2026-12-13-ha-parallel-delivery.md)列出后续依赖。以下结果仅覆盖单机隔离实验。联合场景用时 354.65 秒。首次竞态回归期间增加了网关鉴权模式一致性断言，出现一项失败。统一契约和测试后重跑，63 个 Go 包通过。前端 57 个文件、552 项测试通过。Linux amd64、arm64 构建及节点安装脚本检查通过。

- `HA_APP_GATEWAY_LIVE=1 go test -tags=integration -count=1 -run TestLiveGatewayDrain -v ./internal/haappgateway` 使用真实 Envoy 和分段响应。请求持续 7 秒，首次停止在 2 秒后超时，原容器保留。新连接无法再访问监听端口，其他容器不能访问 9901。重试时原请求完整返回后才删除容器。
- `HA_APPS_LIVE=1 HA_APPS_GATEWAY_LIVE=1 go test -race -tags=integration -count=1 -run TestLiveApps ./internal/haapps` 覆盖合法项目令牌、用户令牌、缺失、签名不符、过期、未来签发或尚未生效、角色和算法不符。测试函数读取不到签名密钥。此项不验证外部身份提供商。
- 在上面的托管函数发布场景启用迁移 040 和 041。经管理接口二次确认管理员密码后签发五分钟项目 anon 令牌。新版和回滚后的旧版均经网关和两个 Edge 副本直连检查，缺少令牌返回 401，带令牌时返回正确的版本标记和 POST 内容。运行中的选中版本拒绝删除。回滚后可重复删除已替换版本，停用并删除剩余版本后列表为空。
- 删除历史记录仅回收 Manager 配额，不删除已落盘的节点源码。既有未启用 JWT 的运行记录保留旧身份，升级必须停掉全部网关和应用再启动。新网关采用优雅排空，旧参数容器沿用升级前的清理方式。

## 并行批次：增量备份、连接池排空和集群规划

- PostgreSQL 17.6 首次导出后再次写入并归档，副本增量同步，移除源实例后从副本回放到新的 LSN。单测另覆盖重复执行、中断续传、损坏、挂载替换和演练结果脱敏。目标是本地独立目录，未验证异地文件系统。
- Supavisor 2.9.5 的 5432 和 6543 各有一个真实 psql 客户端。隔离期间拒绝新连接，旧会话正常退出后停池、迁移租户、重启、验证 SQL 并恢复入口。两个地址指向同一 PostgreSQL 实例。没有验证主库故障或跨机租约。
- 预检覆盖不对称副本、负余量、过期采样和不可用席位。向导回归包括往返编辑、手动提交和异常报告。前端 58 文件共 555 项通过。Go 竞态测试 63 个包通过，另通过集成标签静态检查、前端类型检查和生产构建、Manager 与 Provisioner 的 Linux amd64 和 arm64 编译。

在已缓存相应镜像且可使用 Docker 的独立开发环境按需复现，检查结果没有跳过测试。

```sh
SBI_TEST_BACKUP_IMAGE=supabase/postgres:17.6.1.136 go test -tags=integration -count=1 -v -run '^TestSyncExportDocker$' ./apps/provisioner/internal/dbbackup
HA_POOLER_LAB=1 HA_POOLER_TCP_LAB=1 go test -tags=integration -count=1 -v -run '^TestIsolatedTenant$' ./apps/provisioner/internal/hapooler
```

## 第二批：恢复点比较、双信任、联合维护和多席应用

- `SBI_TEST_BACKUP_IMAGE=supabase/postgres:17.6.1.136 go test -tags=integration -count=1 -run '^TestLocalPointDocker$' ./apps/provisioner/internal/dbbackup` 通过。删除源实例后两份恢复点比对出一个未变对象。Docker Desktop 的挂载不支持扩展属性，测试使用 Linux tmpfs 和属性桥接。增删改计数由单测覆盖。
- 三席混合代次 TLS 握手和退役身份拒绝通过。同进程多 TCP 入口联合维护覆盖失去租约、部分入口失效和回执丢失。尚未验证跨机证书重载或入口协调。
- 批量应用测试覆盖席位失败、版本变化、旧鉴权状态、路由快照变化和界面确认。双网关联调脚本增加 AC 批量启动及重复提交断言，本批未执行该完整场景。
- Go 竞态测试 63 个包通过，追加版本固定后复跑相关竞态用例。前端 58 文件 556 项通过。集成标签静态检查、前端构建、Linux amd64 与 arm64 编译通过。

## 第三批：停库核验、证书暂存、写主观测和日志计数

- TestRestorePointDocker 在 PostgreSQL 17.6.1.136 和 17.6.1.156 通过。源库和仓库移除后可核验停库卷。运行中拒绝核验，配置漂移和错误角色标记会阻止启动。
- 双 CA 暂存覆盖并发、错误回执、损坏、链接与退役。写主判定使用模拟观测，验证 Patroni、SQL、etcd 租约与时间线，观测超过 10 秒不可复用。未执行实际隔离。
- `HA_APPS_LIVE=1 go test -tags=integration -count=1 -run '^TestLiveApps$' ./internal/haapps` 验证 Docker local 限额驱动、实际应用计数与函数回归。原有 none 驱动不支持读取，保留为默认值。管理端部分结果、回执绑定和 UI 脱敏另有测试，未做跨机全链路联调。
- Go 竞态测试 63 个包通过，增加可选驱动后复跑相关用例。节点安装脚本、静态检查、Linux 双架构编译及前端构建通过。前端并发回归出现超时，以两个 worker、15 秒测试超时重跑 58 文件 557 项全部通过。

## 第四批：备库重入、双信任 RPC、写入许可和多文件函数

- 备库守卫在本机 Bash 执行 16 种输入，覆盖首次空卷、已认领卷清空、异常角色标记、配置不完整与控制文件检查失败。没有执行跨机旧主修复。
- 本机 mTLS 测试覆盖两代证书暂存、回执丢失后的重试、摘要篡改、旧 Agent 拒绝和退役。三席并行暂存与复核另用模拟 Agent 测试。没有改变运行中服务的信任根。
- WriterGate 每两秒重新观测，独立计时器限制授权最长 10 秒，证书过期更早时以证书期限为准。准入与撤销竞态用例重复十次。未接入生产网关或实际隔离设备。
- 原单文件和双文件函数均已通过本机 Docker Edge Runtime 实测。双文件入口从同目录导入 reply.ts，覆盖鉴权调用、无源码复核、缺文件拒绝和停止清理。制品摘要、加密、只读挂载、非法文件名和文件损坏由单测覆盖。
- Go 竞态测试 63 个包通过，三席复核与模块加密补充后重跑 hapreflight 全包竞态测试。前端 58 文件 558 项通过，另通过生产构建、集成标签静态检查及 Linux amd64 和 arm64 编译。

```sh
HA_APPS_LIVE=1 HA_APPS_MODULES_LIVE=1 go test -tags=integration -count=1 -run '^TestLiveApps$' ./internal/haapps
go test -race -run 'TestHATrustRotationRPC|TestTrustOverlap|TestWriterGate|TestStandbyGuard' ./apps/manager/internal/nodes ./apps/manager/internal/hapreflight ./internal/hapgprimary
```

## 第五批：候选证书、写入口撤销、旧主检查和函数更新

- SQLite 042 覆盖重开后回执保留和并发变更拒绝。三席文件存储测试验证安装中断清理、丢失回执续作、候选清理和原代保留。未执行服务重载。
- SQLite 043 从旧版活动选择回填各应用版本，验证旧摘要删除保护、网关拒绝混合版本、回退后恢复启动，以及网关存在时拒绝改目标。逐席操作尚未进行跨机联调。
- TCP 回环测试覆盖半关闭、连接上限、许可续期与撤销。PostgreSQL 17.6 隔离测试通过真实 psql 写入，模拟权威观测失效后未提交事务回滚，拒绝新连接，恢复后只读到已提交记录。已发送给数据库的字节无法撤回。旧主探针另验证真实控制字段。未模拟实际主机故障，也未执行数据修复。
- 63 个 Go 包通过竞态回归，补充迁移场景后另跑存储竞态用例。前端 59 文件 560 项通过，完成生产构建、集成标签静态检查和 Linux amd64、arm64 编译。

```sh
HA_WRITER_GATE_LIVE=1 go test -tags=integration -count=1 -run '^TestWriterIngressDocker$' ./internal/hapgprimary
HA_REWIND_PROBE_LIVE=1 go test -tags=integration -count=1 -run '^TestRewindProbeLive$' ./internal/hapgprimary
```

## 第六批：轮换演练、旧主预演、写入口和逐席网关

- 三席依次增加双信任、换叶证书、移除旧根，再逆序恢复。9 次前进与 9 次恢复逐步做真实 TLS 握手，覆盖丢回执和恢复未确认。使用本地模拟重载器，未改变运行中的服务。
- PostgreSQL 17.6.1.156 在隔离环境创建分叉及无需修复两种场景。旧主和已停库的独立源快照均只读挂载，禁用网络，执行 `pg_rewind --dry-run --no-ensure-shutdown` 后两端摘要未变。未执行修复或重新入群。
- Agent 写入口测试覆盖显式启用、任期及容器网络变化。未验证跨机自动升主。
- 两个真实 Envoy 对接模拟业务后端，停 A 网关及后端后 C 仍可访问，恢复 A 后两席均通过。未验证完整业务流量下的发布连续性。

```sh
go test -race -count=1 -run 'TestRotationRehearsalTLS|TestTrialReversal|TestLocalGatewayModeIsPinned' ./apps/manager/internal/hapreflight
go test -race ./internal/nodeapi ./apps/provisioner/internal/nodeagent
HA_REWIND_DRY_LIVE=1 go test -tags=integration -count=1 -run '^TestRewindDryRunLive$' ./internal/hapgprimary
HA_APP_GATEWAY_LIVE=1 go test -tags=integration -count=1 -run '^TestLiveLocalGateways$' ./internal/haappgateway
```

## 第七批：真实 SQL 重载、离线快照、热交接和发布恢复

- PostgreSQL 17.6.1.156 容器内用真实重载和新 TLS 连接核对双根、新叶、移除旧根及逆序恢复。模拟新叶验证后丢回执，回切并核验旧叶。调用方须提供独占运行目录、回环连接和同步重载函数。返回 `ErrPostgresUnconfirmed` 时停止处理下一席。未重载 Patroni、etcd 或现有会话。
- 在隔离 tmpfs 生成分叉数据库，从停库副本独立复制，确认修改源不影响副本，拒绝带 standby.signal 的源，实际 pg_rewind 预演识别分叉。卷检查及回执由单元测试覆盖。可信恢复方须独占暂存卷，失败时保留可能的部分卷供排查。采集后重新观测主任期再做预演。
- 写入口测试覆盖配置替换、无证明拒绝、撤销旧监听、旧授权回放及实时归属缺失。只在当前进程内阻止旧文件恢复。
- 发布目标与席位同事务保存。验证本席网关摘流提示、停止中对账、应用重启、反向回退、网关恢复和全部应用已停时的恢复提示。页面不会自动发送变更请求。

```sh
HA_PG_RELOAD_LIVE=1 go test -tags=integration -count=1 -run '^TestPostgresReloadDocker$' ./internal/hatruststore
HA_REWIND_CAPTURE_LIVE=1 go test -tags=integration -count=1 -run '^TestRewindCaptureLive$' ./internal/hapgprimary
go test -race -run 'TestAgentWriterIngress|TestWriterRunOwnershipAndInterlock|TestRewindCapture' ./internal/nodeapi ./apps/manager/internal/store ./internal/hapgprimary
npm run test --workspace apps/web -- --run src/features/ha/FunctionVersions.test.tsx
```

## 第八批：三实例轮换、隔离修复、持久撤销和发布排空

- 一个无网络容器中运行三个 PostgreSQL 实例。第 1 步中断，B 席切叶证书后模拟丢回执，恢复至第 1 步，继续至第 9 步，重复请求后逆序回退。状态无法核实时停止。使用本地运行目录、回环地址及重载函数，未跨机调用。
- 真实 PG17 分叉后仅改写隔离副本，原旧主及快照的文件哈希不变。仅测试中启动修复副本，SQL 验证新主表存在、旧分支独有表消失。运行时代码不启动修复卷，也不替换旧主。
- Agent 验证正常重启、持久撤销、记录缺失或损坏和独占锁。未覆盖整盘回滚。
- Manager 测试覆盖其他席探测失败、目标摘要不符、并发排空冲突及停止回执丢失后的对账。界面测试核对显式确认和请求路径。未接真实外部流量控制器。

```sh
HA_PG_ROTATION_LIVE=1 HA_PG_RELOAD_LIVE=1 go test -tags=integration -count=1 -run '^TestPostgres(Rotation|Reload)Docker$' ./internal/hatruststore
HA_REWIND_REPAIR_LIVE=1 go test -tags=integration -count=1 -run '^TestRewindRepairLive$' ./internal/hapgprimary
go test -race -run 'TestAgentWriterIngress|TestWriterRunOwnershipAndInterlock|TestDrainRolloutGate|TestHAFunctionBoundary' ./internal/nodeapi ./apps/manager/internal/store ./apps/manager/internal/hapreflight ./apps/manager/internal/httpapi
```

## 第九批：跟随验证、单席重载、安装挂载和发布恢复

- PG17 私有 Unix socket 下启动上游副本与跟随副本。确认流复制、新写入回放、旧分支消失、跟随端拒绝写入。原旧主、新主快照和修复卷的文件哈希不变。运行时代码只准备隔离验证卷。
- Agent 处理器在已验证 TLS 上下文的测试替身下对真实 PG17 重载，正反六步、幂等重试、无授权拒绝通过。Manager 回环 mTLS 测试单独核对路径、有效回执、丢失回执、阶段跳跃与未启用接口。没有跨机端到端结论。
- 安装脚本使用 Docker 替身核对只读预检、运行挂载和显式开关。写入口单测核对独立状态目录。
- SQLite 测试覆盖排空未完成、旧目标、停止中重试、应用已停、替代应用已启动及网关完成后清除排空 ID。页面测试检查确认步骤及请求路径。尚未在完整集群上执行一次连续发布。

```sh
HA_REWIND_FOLLOW_LIVE=1 go test -tags=integration -count=1 -run '^TestRewindFollowerLive$' ./internal/hapgprimary
HA_AGENT_PG_RELOAD_LIVE=1 go test -tags=integration -count=1 -run '^TestAgentPostgresReloadDocker$' ./internal/nodeapi
go test -race -run 'TestHATrustRotationRPC|TestWriterRunOwnershipAndInterlock|TestHAFunctionBoundary' ./apps/manager/internal/nodes ./apps/manager/internal/store ./apps/manager/internal/httpapi
bash scripts/test-install-supabase-node.sh
```

## 第十批：证书阶段、重入验证、切主决策和连续发布

- Manager 使用真实证书、模拟节点回执及 SQLite 重启测试验证正反向推进、待确认重试和候选保护。HTTP 边界测试及页面模拟覆盖预览、错位摘要和丢回执。未在三个独立 Agent 上联调。
- 隔离 PG17 实例从独立副本启动，在从库重启前后分别确认两端 WAL 回放和只读状态，四份输入目录摘要不变。返回验证回执，不替换生产卷。
- 两次仲裁观测间使用固定 Ed25519 公钥校验独立隔离端的随机挑战签名，绑定旧任期、候选席及最终刷盘位置。严格同步必须追平，异步受延迟上限约束。短期建议不授权写入或提升。探针为本地替身。
- 连续发布测试使用模拟网关，覆盖第二席中断、旧审批失效、恢复后跳过已完成席、网关异常及恢复后复核失败。没有对外部上游执行摘流。

```sh
HA_REWIND_REJOIN_LIVE=1 go test -tags=integration -count=1 -run '^TestRewindRejoinLive$' ./internal/hapgprimary
go test -race -run 'TestPostgresPhaseResume|TestPostgresCheckpointRestart|TestFailover|TestRewindRejoin|TestRolloutBatch|TestRotationAndReleaseBoundary|TestHAFunctionBoundary' ./apps/manager/internal/hapreflight ./apps/manager/internal/httpapi ./apps/manager/internal/store ./internal/hapgprimary
```

## 第十一批：etcd 切换与观测、换卷演练、在线摘流

- 固定摘要的 etcd 3.6.10 单成员容器验证客户端和成员证书、正反六步、重复调用、缺票拒绝及启动失败恢复。其他两票的可用性为测试替身，正式托管容器未重启。
- 真实 etcd mTLS 事务验证 leader 删除与空位观测，历史压缩、间隔超过 4096 个修订、期间重新出现 leader 或维护状态均拒绝。提升执行测试使用回调替身，未调用生产提升。
- PG17 临时数据验证独立卷内 PGDATA 指针切换、故障回退及重启后 WAL 回放。四份输入不改写。输出含演练写入，禁止用于生产。
- 本地 HTTP 和 Unix 套接字测试覆盖请求路径与授权头转发、在途请求排空、多控制端互斥、重启保留摘流和恢复。Manager 模拟测试分别检查三项容量不足、第二席失败及恢复。独立 Docker 网络中运行新上游、两个真实 Envoy 及模拟业务后端。依次确认 A/C 轮询、摘掉 A 后仅 C 响应、恢复后 A/C 轮询。Compose 只做配置解析，未对完整部署执行在线发布。

以下两个 APK 变量均应指向已缓存且摘要匹配的 etcd 3.6.10 软件包。缺少输入时相应测试会跳过。

```sh
HA_APP_GATEWAY_LIVE=1 HA_EDGE_LIVE=1 go test -tags=integration -count=1 -run '^TestLivePrivateEdge$' ./internal/haappgateway
HA_ETCD_RELOAD_APK="$ETCD_APK" go test -tags=integration -count=1 -run '^TestEtcdReloadDocker$' ./internal/hatruststore
HA_ETCD_VACANCY_APK="$ETCD_APK" go test -tags=integration -count=1 -run '^TestEtcdVacancyDocker$' ./internal/hapgprimary
HA_REWIND_SWAP_LIVE=1 HA_REWIND_REJOIN_LIVE=1 go test -tags=integration -count=1 -run '^TestRewind(Swap|Rejoin)Live$' ./internal/hapgprimary
go test -race -run 'TestFailover|TestEdge|TestManagedRollout' ./internal/hapgprimary ./internal/haedge ./apps/manager/internal/hapreflight
```

## 第十二批：联合换证、干净跟随卷、采样和双入口

- Patroni 4.1.0、etcd 和 PG17 在隔离环境完成证书正反六步、幂等、错误集群拒绝与失败回退。通过本地进程信号触发，尚未在跨机 Agent 上调度。
- 从旧主和可信快照重新执行修复，隔离 PG17 通过回环 TCP、SCRAM 和 verify-full 回放新 WAL，主端确认 TLS，旧分支消失，输入摘要不变。禁止将演练卷直接作为生产输入。真实启动、检查和停止回调仍需集成。
- PG17 私有 Unix socket 验证复制进度、断连与暂停。etcd 3.6.10 mTLS 读取旧主消失前的 /sync 历史。采样脚本中的 Patroni 和 TLS 身份检查有测试替身，未验证跨节点汇聚。
- 两个上游与两个 Envoy 在独立 Docker 网络中运行。停止 A 后两入口只转发 C，全停时都返回 503，恢复后重新轮询。关闭首个上游后，直接请求第二个上游仍可访问两席。双控制套接字另测部分排空、失联与恢复。未验证外部负载均衡自动换址或宿主机故障。

```sh
HA_PATRONI_RELOAD_CACHE="$PATRONI_CACHE" go test -tags=integration -count=1 -run '^TestPatroniReloadDocker$' ./internal/hatruststore
HA_REWIND_HANDOFF_LIVE=1 go test -tags=integration -count=1 -run '^TestRewindHandoffLive$' ./internal/hapgprimary
HA_ETCD_VACANCY_APK="$ETCD_APK" HA_REPLICA_SAMPLE_LIVE=1 go test -tags=integration -count=1 -run '^Test(ReplicaSampleDocker|EtcdVacancyDocker)$' ./internal/hapgprimary
HA_APP_GATEWAY_LIVE=1 HA_EDGE_LIVE=1 go test -tags=integration -count=1 -run '^TestLivePrivateEdge$' ./internal/haappgateway
go test -race -count=3 ./internal/haedge
```

## 复现和回归范围

运行环境为 macOS、Docker Desktop、Linux arm64 容器、约 8 GiB 引擎内存。实验均使用独立项目、临时数据与生成的凭据。运行镜像及依赖见[数据库实验手册](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-lab.md)和[应用实验手册](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/replica-lab.md)。

- 此前离线初始化阶段的全量 Go 竞态测试及新增用例覆盖 58 个包。`go vet -tags=integration ./...`、项目编译、Linux amd64 和 arm64 的 Manager 与 Provisioner 交叉编译通过。前端 51 个文件共 508 个用例通过，类型检查与构建通过。前一轮持久分配的首次全量测试中，旧认证页的 JWT 过期时间字段等待首次加载超时，468 项通过。未改代码，用相同的双工作进程命令全量重跑后 469 项全部通过。
- 本轮复测通过 Manager 单机/集群安装脚本、Nginx Agent 安装权限及验收清理隔离检查。重启测试首次在 macOS 下因临时目录尾部斜杠导致符号链接目标字符串不一致。修正[测试脚本](../../../scripts/test-nginx-proxy-agent-restart.sh)后，系统默认目录与不带尾斜杠的目录均通过。未改 Agent 运行行为。
- 单机复测用当前源码编译的二进制和前端构建产物，基于本机运行时镜像创建独立标签，使用仓库固定的 `self-hosted/v0.8.0` 模板。首次安装前只固定模板引用，内容摘要保留在缓存并验证，成功应用后才记入项目。原有初始化保护和模板期望摘要保持不变。早先默认在线模板和容量基线见 [P0 记录](2026-12-12-deployment-modes-p0-validation.md)。
- `TestConfigurationReconcile`、`TestFunctionLogs` 必测项、检查失败后的 Auth 重建及 `make verify-function-log-pipeline` 通过。本次跳过可选的 Logflare/Vector 联合场景，本机未缓存对应镜像。未对已有项目运行安装命令，未执行真实 Ubuntu 升级。
- 常规检查入口包括 `make test-node-routing`、`make test-ha-stage-linux`、`make test-lab-guards`（55 项 HA 和 11 项应用副本离线检查，后者含 20 个 Node 测试）、`make test-isolated-recovery`、`make test-local-recovery-points` 和 `make test-database-backups`。使用 `make test-replica-lab`、`make test-replica-peak`、`make test-replica-rollout` 和 `make test-session-lab` 复测应用层。`make test-ha-lab`、`make test-ha-staged-bootstrap`、`make test-ha-allocated-bootstrap`、`make test-ha-workspace`、`make test-ha-dcs-tls` 与 `make test-ha-reconnect` 需指定依赖目录 `HA_CACHE` 与全新的 `HA_REPORT` 路径。断网和单机副本需要按[实验手册](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-lab.md#可选的网络隔离与单机副本)额外指定 `--partition --standalone-copy`。

`make test-session-failover` 使用相同的 `HA_CACHE` 和一个新的 `HA_REPORT` 文件路径。见[联动步骤、失败记录与判定条件](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/replica-lab.md#主库硬停时的连接恢复)。

## 发布前尚需实现和验证

预检没有接管写流量的权限。集群生命周期、故障隔离及恢复对账仍需接入 Manager 和节点执行链路。项目密钥由 Manager 加密保存。启动数据库时按席位交付所需凭据，备库根密钥经 Manager 内存转发。正式运行前还要接入跨机私网配置、业务证书与项目应用密钥分发、应用工作负载及其运行代次。跨节点制品分发、统一限流、后台任务唯一性、日志去重、自动排空对象写入、冗余对象后端、外部密钥及 TLS 的恢复仍需集成。

现有恢复点、数据库时间点回放、数据库接管和应用副本实验分别提供证据。它们无法相互替代。整实例双向迁移、真实故障域丢失和原地域不可用时的恢复需按[单列验收清单](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-host-acceptance.md)执行，完成并复核前维持 HA 创建和自动切流关闭。
