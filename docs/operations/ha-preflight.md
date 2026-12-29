# 集群部署预检与容量规划（预览）

本页适用于[原生三席 HA 兼容模式](native-ha-compat.md)。已有原生 HA 记录的集群版 Manager 自动保留入口。新环境如需这套方案，在集群版 Manager 设置 `SBI_NATIVE_HA=1` 并重启服务。K3s 项目使用 [V3 流程](k3s-v3.md)。

以管理员登录，从 **Projects → New project → Native HA (Patroni)** 进入 `/ha/preflight`。单机 Manager 不显示这个入口，也不注册预检 API。已有项目和 **New project** 保持原来的单机流程。节点接入见[节点管理手册](managed-nodes.md)。

从 **Nodes** 查看节点资源，从 **Clusters** 查看各席位进度。**Backups** 汇总项目备份，只有与当前项目修订匹配的本地恢复点可带入迁移预检。若来源已变化，返回备份页重新选择。预检不会触发[对象迁移](ha-storage-migration.md)、[数据库复制](ha-postgres-migration.md)或[异地隔离恢复](ha-region.md)。

**预检只读，生产发布仍锁定。** 可以在节点尚未到齐时计算连接预算、找出缺口。检查不会保存方案、预留端口、修改项目、恢复数据、调整选主或切换流量。所有数字初始为演算示例，需要按当前应用配置、业务峰值和故障演练结果修改。离开页面会丢弃未预留的草稿。通过预检后，可单独选择临时预留。

向导支持在五步之间往返编辑，最后核对草稿摘要。切换步骤不会提交预检或创建生产集群。修改草稿后应重新执行预检。

## 创建或续建私有集群

在三节点完成预检、预留、暂存、持久分配和临时文件清理后，进入 **Clusters → Manage allocation**。仅支持无迁移来源的新分配。要求至少两个写代理席位、两个网关席位，每个应用席位同时部署 PostgREST 和 Functions，每席最多一个网关。先按后文准备各 Agent 的运行时、网络和镜像。此操作会在节点落盘并监听私网端口。

输入 Server slug，选择 **Create or resume private cluster**，复核节点和主机名后输入 `CREATE <slug>` 确认。Manager 按顺序处理身份、工作区、证书、etcd、数据库主备、写代理、应用和私网网关，并核对路由。页面每五秒刷新执行记录。成功的 `private-ready` 回执只代表本次启动检查，公网域名和流量保持不变。

操作通过 `POST /api/ha/allocations/{id}/create` 提交，要求管理员会话、CSRF 及 JSON 正文，例如 `{"slug":"team-1","confirm":"CREATE team-1"}`。中断时保留已经落盘的记录。刷新并检查各席位与报错阶段，处理证书、镜像、维护锁或切主状态，再以同一 slug 续建。不要用重新分配或清空数据处理超时。需要逐步控制时仍可使用原有分步操作。

从 Backups [保存并部署策略](ha-delivery.md#管理-ha-在线备份策略)，在备份机启用[在线数据库备份](ha-postgres-migration.md#ha-在线基础备份策略)。需要联合保护数据库与对象时，使用[HA 地域恢复包](ha-region-cluster.md)。[切换编排](ha-cutover.md)要求站点提供隔离、部署和路由适配程序。

## 操作顺序

1. **Nodes** 选择 A、B、C 三个节点。建议各占一个独立故障域，每台持有完整 PostgreSQL 副本和一个仲裁票。按拟部署位置分配 HTTP/WebSocket、SQL 池和数据库写入口。选择后固定凭据代次。凭据轮换、撤销或失联时重新检查，禁止用本机补位。
2. **Routing** 填写稳定的 DNS 名称和分配范围内的节点监听端口，区分会话池和事务池。每类入口至少两台主机，失去任一故障域后各类入口仍须可用。HTTP 入口需要本机 Gateway，SQL 入口需要本机 Supavisor。应用后端、管理 SQL、会话池、事务池和启用的直连都应经过同一主库写入口。选择固定成员会显示绕行风险。外部负载均衡器终止 TLS 或由各 HTTP 节点托管 TLS。
3. **Recovery** 选择复制策略、目标对象存储和迁移依据。异步复制可能丢失已确认写入，严格同步在没有合格备库时可能暂停写入。结合业务要求检查冲突。多主机需要有独立冗余的共享对象后端。选择本机或受管节点上的单机项目及其当前配置修订的[本机恢复点](local-recovery-points.md)。新项目暂时没有迁移来源时可以留空，报告会保留缺少恢复证据的提示。
4. **Capacity** 输入各节点应有的空闲 CPU 核数、内存与磁盘下限。需包含完整数据库、项目资产、发布重叠和高峰负载开销。设置 PostgreSQL 上限、各路径的连接池与预留。对每类服务填写每个席位的副本数、经压测确定的最低可用数量 **Min** 和滚动发布时同时额外存活的数量 **Extra**。
5. 选择 **Run preflight**。**Plan review** 列出当前问题，**View capacity** 展开到本次检查的预算、逐域故障和节点证据。修改输入后重新检查。**Refresh inventory** 更新已接入节点和单机项目，已换代的节点需重新选择。检查结果只反映采样当时的状态。
6. 如需为这次试验占用资源，选择 **Reserve for 15 min**。Manager 重新采样后，在同一事务中记下方案、报告、三台主机的端口和资源预算。任一冲突均不占用任何新资源。新建项目允许唯一的缺少迁移来源提示。若选了迁移来源，必须选择对应的当前修订、已成功发布的本机恢复点。
7. **View reservations** 可在刷新页面或 Manager 重启后查看未到期的方案。展开可查看逐台服务、副本、端口及预算。**Load plan** 复制到编辑区。旧预留不会随编辑改变。如需复核同一组端口，使用原记录的 **Verify again**。新预检会把现有预留视为占用。
8. **Verify again** 只读取原记录。Manager 复查故障域、代次、恢复依据和资源归属，再经 mTLS 将各席位的任务分别交给目标 Agent 检查。节点核对程序摘要、空闲资源和端口，回执绑定本次随机挑战和请求。返回前再检查并发释放、换代与到期。旧 Agent 需升级才能通过复核。任一成员失败时不生成数据库配置。
9. **Download preview JSON** 导出本次复核的数据库预览，包含每台的初始化职责、卷名、独立的 Patroni scope、etcd 参数和 Envoy 主库探针。全新实例在 A 引导一次，有来源时 A 从恢复点开始，B、C 均从独立空卷克隆。预览不含凭据，使用隔离网络别名与实验参数，不可直接部署到主机。实际主库角色以运行时仲裁为准。
10. 可选的 **Stage configuration** 会向三台已开启项目管理的 Agent 写入各自的无凭据 JSON。Manager 重新复核预留并探测三台的暂存协议。Agent 根据内置模板渲染本席位，核对 SHA-256 后独占写入。三台都重新读取文件并校验一致、Manager 最终事务复核资源仍有效，才显示暂存成功。此操作不会启动服务、写入数据库卷、切换流量或续期。
11. 在 **Staged configurations** 查看进度和摘要。**Refresh stages** 读取 Manager 记录。有效期内可选 **Recheck files**，重新核对资源归属和节点代次，让三台 Agent 回读本次文件并核验摘要。显示的时间仅代表本次结果。文件缺失或变化时检查失败，不覆盖、不删除，也不延长预留。若清理已开始，迟到的复核响应不能确认成功。
12. 只做临时检查时，选择 **Clean up**，等三台都确认后再点 **Release**。临时预留 15 分钟后自动失效。需要长期保留全新实例的资源时，使用下方的 **Allocate resources**。请在计划轮换节点凭据、变更工作目录或关闭集群模式前完成暂存清理。

### 持久分配

1. 仅限无迁移来源的全新方案。确认三台都已暂存、预留仍有效，选择 **Allocate resources → Confirm allocation**。Manager 再次核对节点、资源、文件和摘要。在同一笔 SQLite 事务中保留原端口与容量归属、保存配置并登记临时文件清理任务。分配 ID 沿用原预留 ID，数据库 scope 保持为 `sbi-ha-<分配 ID>`。
2. 打开 **Persistent allocations**。此记录**不会自动到期**，即使 Manager 重启或规划期已过，仍会阻止受管项目或其他预留占用这些端口。不会绑定宿主机端口、启动项目、创建持久卷或切换流量。外部程序仍可能占用主机资源。分配后若网络中断，应先刷新分配和暂存列表。在相同暂存尝试上重试只会返回同一份有效分配。
3. **Download configuration** 下载完整无凭据的分配记录。请按内部配置保管，文件含节点标识、程序配置及入口域名。记录的 `configSha256` 覆盖 ID、尝试 ID、scope、UTC 创建时间、计划、成员与数据库配置，按 RFC 8785 规范化 JSON 后计算。校验时排除顶层 `state` 与 `configSha256`，不能直接计算下载文件的字节摘要。该值用于检查数据完整性，不能充当签名或部署凭据。
4. 三台临时文件都清理后，**Recheck allocation** 按原代次与构建重新检查当前心跳、端口、实际余量和其他项目的资源冲突。复核不会修改分配、重新生成文件或改变节点。节点换代、离线或被外部进程占用时，先排查冲突。分配将继续保留。
5. 可继续[准备 Server 身份](#准备-server-身份)。未准备身份时，选择 **Release allocation → Confirm release** 即可归还资源。暂存清理未完成时先用 **Retry cleanup**。若记录损坏或原节点失联且已换代，系统保留占用，须核对原主机与控制面备份，当前没有强制释放入口。

### 准备 Server 身份

1. 在 **Persistent allocations** 输入 **Server slug**，选择 **Prepare server → Confirm preparation**。与单机规则一致，使用 1 至 63 个小写英文字母、数字或内部连字符。Manager 沿用分配 ID 和 scope，固定第一代启动清单，保留 slug 和方案的 HTTP 主机名。已有单机项目、待发布域名或其他 Server 占用时会拒绝。此约束仅在同一 Manager 内生效，不注册 DNS，也不保留外部 SQL 或写入口域名。
2. 首次准备会实时检查三台 Agent。清单记录各席位的节点、凭据代次、初始化职责、端口及服务副本数，同时生成一套新项目密钥。Manager 使用现有主密钥和 AES-256-GCM 加密，将密文与清单在同一事务保存。请分开保管控制面备份和主密钥。密钥未下发至节点，**Prepared** 不会创建可运行项目、数据库、卷或流量入口。
3. 提交后若断线，先用 **Refresh allocations**。相同分配和 slug 可取回同一清单，重试不会换密钥。选择 **Download manifest** 下载无凭据清单。按 RFC 8785 规范化除顶层 `state`、`manifestSha256` 外的字段，计算 SHA-256。清单含 `configSha256`，可与原分配核对。请将下载文件按内部拓扑资料保管。
4. 用 **Recheck server** 验证密钥可解密、清单与分配匹配，并重新检查三台节点及资源。复核只反映检查时的状态。密钥校验失败时保留原记录，核实 Manager 主密钥及 SQLite 备份，避免用退役操作排查。
5. **Retire server → Confirm retirement** 永久作废该身份和密钥，并从当前记录移除密文。历史备份仍可能含有密文。若准备过节点工作目录或下发过 etcd 证书，必须先分别完成三台节点的清理。清理完成后，退役本身无需节点在线且不能撤销。此时 slug、HTTP 主机名和资源仍被占用。选择 **Release allocation → Confirm release** 才能归还。新申请会获得不同的 ID，旧请求不能使已退役的身份重新生效。两步操作均不删除单机项目或宿主机数据。

### 连续启动实验数据库

启用 HA 的 Manager 可从 **New project → Plan a three-node HA cluster (lab)** 进入。新建空集群完成预检、预留、暂存、分配和 Server 身份准备后，先按下文在三台 Agent 启用写代理支持。选择 **Start or resume HA database → Confirm database startup**。此入口不用于迁移已有项目。

保持面板打开。浏览器按顺序复核清单、准备工作目录和证书、启动 etcd、初始化 PostgreSQL、启动 A 主库、克隆 B 和 C，最后启动计划中的私网写代理。严格同步模式在备库加入前可能阻塞写入。选择数据库启动时，应用和网关仍需单独启动。

如需连续启动，在同一位置改选 **Start or resume HA lab → Confirm lab startup**。先启用三台 Agent 的写代理和 `--ha-apps on`，按下文缓存应用和网关镜像。要求 PostgREST 与 Functions 同席部署，至少两个应用席位各规划一个网关。写代理就绪后，Manager 批量复核并启动应用，浏览器核对全部副本后逐席启动指向全部应用的 Envoy。已有网关时仅复核匹配当前应用的跨席路由并补齐缺失网关，不覆盖本席路由或旧版网关。

从项目私网访问 `http://managed-gateway:8080/functions/v1/health`。网关不提供公网鉴权，不要公开端口。Auth、Storage 和 Supavisor 需要在启动前[显式启用](#在新实验集群启用-authstorage-和-supavisor)。

关闭面板后，已发送的操作可能继续完成。再次打开 **View reservations**，找到原分配并重新确认启动。浏览器重新读取 Manager 记录并复核已完成的步骤。遇到未完成的记录、状态不匹配或切换中的集群，先用对应的分步控件处理。此流程不会自动删除数据或回滚。

### 整组停服与恢复

计划维护前，确保 etcd 正在运行、主库在 A，且没有待完成的启动和切换。选择 **Enter maintenance → Block startup**。Manager 在数据库中保存维护状态，跨会话和重启生效。进入维护后可检查和停止服务，但不能通过 Manager 创建新的运行实例、重启发布席位或发起切主。进入维护本身不会中断流量。此状态只约束 Manager，不能替代独立控制器的 etcd 维护标记或旧主隔离。


先从上游移走 HTTP 和 SQL 流量，等待在途请求完成。若曾切主，先完成回切至 A。打开 **View reservations → Persistent allocations**，选择目标 Server 下的 **Stop HA lab**，核对项目和节点，再选择 **Traffic moved, stop lab**。此确认表示操作员已移走流量，Manager 不会修改上游负载均衡配置。

维护期间确认整组停服后，当前版本的 Manager 持久记录维护令牌与 etcd 运行 ID，按网关、应用、写代理、备库、主库、etcd 的顺序停服。关闭页面或 Manager 重启后会从未确认的依赖继续。状态不明时保留记录，禁止提前解除维护或开始 PostgreSQL 证书轮换。界面显示待完成状态并定期刷新。保留数据库卷、工作目录、证书和持久分配。

接口为 `POST /api/ha/servers/{serverId}/maintenance/{holdId}/shutdown/{runId}`，请求体为空。204 表示完成，503 且错误码为 `HA_SHUTDOWN_PENDING` 时检查 `GET /api/ha/servers` 的 `shutdowns` 映射，不要创建新一轮操作。409 时先核对维护令牌、运行代次与证书轮换状态。未进入维护或使用旧版 Manager 时仍由浏览器分步停服，保持页面打开，中断后再次确认以继续。

维护结束后，选择 **End maintenance → Allow startup**。这只解除当前维护记录，不会自动拉起服务。确认三席证书仍有效且剩余时间超过十分钟。选 **Start or resume HA database** 仅恢复数据库和写代理，或用 **Start or resume HA lab** 恢复应用及网关。复核读写和健康检查后再恢复上游流量。使用本席路由的网关请按原路由模式分步启动。

### 本地检查应用配置

先按[官方模板与离线构建](official-template.md)设置快照目录和摘要，构建数据库镜像时还需提取 SQL。

在 **Persistent allocations** 选择 **Download configuration** 和 **Download manifest**，保存同一 Server 的两个文件。在可信的源码仓库根目录执行以下命令，将路径替换为下载文件。需要 Go 和 Docker Compose。

```bash
go run ./apps/provisioner/cmd/ha-app-check ./allocation.json ./server.json
```

没有实际节点时可以直接检查仓库内的示例。

```bash
sample=apps/provisioner/cmd/ha-app-check/testdata
go run ./apps/provisioner/cmd/ha-app-check "$sample/allocation.json" "$sample/server.json"
```

工具会核对摘要与清单归属，在三个临时目录中分别选择应用配置代次、运行 `docker compose config --quiet`，随后撤销并清理。输出包含清单摘要、按 A、B、C 排列的服务名、各服务计划副本数 `replicasBySeat` 和 `started: false`。使用临时密钥和示例对象存储，未访问 Manager、Agent、数据库或真实存储。摘要不能证明文件来源或当前分配仍有效。检查通过不表示服务已启动或外部域名可以连接。

每席支持 1 到 100 个 PostgREST 副本和 1 到 100 个 Functions 副本。可在三席设置不同数量。多副本 Functions 共享只读代码目录，每个容器使用独立的 Deno 缓存。Gateway、Auth、Storage 和 Supavisor 仍要求每席各一份，每席均有 HTTP 与两个 SQL 端口，使用外部 TLS 和共享对象存储。可选直连必须预留连接预算并选择 writer，使用已核验的冗余写代理，不额外发布数据库端口。Functions 可经本席会话池或直接使用统一写入口。其余数据库客户端直达统一写入口。对不支持的布局会明确报错。此检查不推断用户函数代码的实际连接数。

集群的应用 Compose 使用独立名称，不包含本地数据库和数据库配置卷。`ha-admin` 只运行管理客户端，管理查询要求目标可写。Supavisor 启动时会拒绝已有租户指向其他地址。独立迁移脚本支持核对租户 UUID、原地址、目标地址和回退，调用方必须先隔离入口并完成排空。初始化过程可能短暂监听端口，尚未接入自动流量控制。

HA 应用配置将独立复核脚本以只读方式挂载到 Supavisor 的 `/etc/pooler/verify.exs`。在隔离维护环境中使用原配置进行切换前复核，切换或回退后使用对应的新配置再次复核。传入独立记录的租户行 UUID `HA_EXPECT_TENANT_ID`。在已配置 Supavisor 环境的容器内执行 `/app/bin/supavisor eval "$(cat /etc/pooler/verify.exs)"`。检查使用 Postgrex 只读事务核对实际主库、租户、主机、端口和数据库，不启动监听器。它不会执行迁移、排空或验证业务客户端重连。当前脚本沿用内部 Ecto 连接，不能用仅开放 authenticator 的实验代理连接管理库。

### 运行应用副本实验

默认命令只检查配置。需要实际执行时，在受信仓库根目录使用上一节导出的文件和本机 Docker，显式传入 `--live`。需要缓存模板指定的 PostgREST、Edge Runtime，以及 `public.ecr.aws/supabase/postgres:17.6.1.156` 和 `supabase/postgres-meta:v0.100.1`。临时目录必须可供 Docker 挂载。

```bash
go run ./apps/provisioner/cmd/ha-app-check --live "$sample/allocation.json" "$sample/server.json"
```

工具逐席创建随机命名的隔离网络、临时 PostgreSQL 17 和应用容器。仅启动清单指定数量的 PostgREST 与 Functions，使用临时凭据和本地测试函数。每席这两种服务合计上限为 12，避免实验意外耗尽单机资源。不会发布宿主机端口或访问实际项目的数据库、对象存储和函数代码。

工具先在每个容器的网络命名空间探测 HTTP，再从私网客户端核对 Compose DNS 与容器 IP，对每个副本轮询两次。多副本席位还会停止一个实例，要求健康检查发现故障，随后用相同配置恢复，再次核对容器身份和 HTTP。各席验证后清理。成功输出 `scope=isolated-rest-functions-http` 和 `started=true`，表示本次曾启动服务。客户端轮询仅用于检查所有副本可达，尚未验证网关分流、生产数据库接入或跨机恢复。

### 验证私网 HTTP 网关分流

在上一节环境中额外缓存 `envoyproxy/envoy:v1.39.6`，运行以下命令。默认检查和单独使用 `--live` 时不需要 Envoy。

```bash
go run ./apps/provisioner/cmd/ha-app-check --live --gateway "$sample/allocation.json" "$sample/server.json"
```

每席启动一个独立的 Envoy，整个故障演练使用同一个私网入口 `lab-gateway:8080`。仅路由 `GET /rest/` 和 `GET /functions/health`，分别转发至 PostgREST 根路径和测试函数健康路径。其他路径应返回 404。代理通过 Docker DNS 发现副本并执行主动 HTTP 健康检查。该实验用响应头 `x-lab-upstream` 公开上游地址供探针比对，不能直接作为公网网关配置。

1. 从固定入口发起请求，核对响应中的上游 IP 和端口。两轮连续请求均须覆盖每个存活副本。
2. 停止一个 PostgREST 容器，检查剩余副本接流，再恢复。随后暂停一个 Functions 容器以模拟保留网络地址但不响应的故障，复核后解除暂停。
3. 某类服务只有一个副本时，故障期间该路径必须返回 503，另一条路径仍能提供服务。恢复后再次核对容器身份、健康状态和请求覆盖。

探针允许 DNS 和健康状态短暂收敛，失败后整组重试。通过不代表故障发生时每条请求都成功。输出 `scope=isolated-envoy-http` 和 `gateway` 字段仅记录本轮实验。演练不改动业务网关、认证策略或已部署的项目。

### 准备节点工作目录

在已准备的 Server 下展开 **Node directories and configuration**。准备目录和下发证书可分别执行。工作目录不会随证书到期而清理。**Ready** 只表示最近一次准备时，三台节点的配置一致且数据目录为空。此操作不会初始化数据库、启动容器、挂载证书或发送项目密钥。

1. 选择 **Prepare workspaces → Confirm workspace preparation**。Manager 复核 Server、密钥和资源分配，然后探测三台运行时 Agent。若提示不支持，请先升级 Agent。每个 Server 同时只能有一组未清理的工作目录。
2. Agent 在项目根目录的 `.ha-work-<节点 ID>/<操作 ID>/` 下创建 `pgdata`、`pgconfig` 和 `etcd` 空目录。目录权限为 0700。配置文件 `member.json`、`etcd.json`、`patroni.json` 及有写入口时的 `writer.json` 权限为 0600。A 负责首次初始化，B、C 从主库克隆。每席的摘要绑定操作、清单、节点和凭据代次。三台写完后逐台回读，再确认资源归属。
3. 断线后选择 **Refresh workspaces** 查看进度。**Recheck workspaces** 实时检查三台的目录身份、权限、内容及摘要。重复准备已就绪的目录也只做复核。更换节点凭据、迁移根目录或升级到不兼容的配置模板前，先清理确认未使用的工作目录。
4. 选择 **Remove workspaces → Confirm workspace removal**。对已就绪的操作，Manager 先检查全部三席。任一席无法确认时，清理不会开始。每台 Agent 在本地锁内再次检查，拒绝递归清理、链接、被替换的目录、修改过的配置及任何已有数据。遇到此类情况请保留现场，核查目录归属和使用情况，切勿清空数据库文件来通过检查。
5. 准备失败时，Manager 对三台都发起清理，包括未收到回执的节点。部分清理会保留进度。恢复原 Agent 连接后可选 **Retry workspace cleanup**。集群模式下的后台任务在启动时及每分钟重试待清理和已超过 40 秒的未完成准备。清理完成前不能退役 Server。

清理成功后 Agent 保留 `.removed` 摘要，拒绝迟到的旧写请求。若 Agent 在保存归属记录前崩溃，可能留下随机命名的隐藏 `.pending` 目录。此阶段尚未写入配置或数据，程序会保留无法确认归属的空目录。

### 准备轮换候选证书

先按下一节安装证书。当前代仍然有效时，在证书区选择 **Check rotation candidate**，再选择 **Prepare dual trust**。Manager 为三席生成下一代凭据，逐席下发、复核并记录进度，再请各节点暂存两代公开 CA。新代到期时间必须晚于旧代，刚安装就准备轮换可能因秒级时间精度被拒绝。升级全部 Agent 后再操作。

检查候选 ID、有效期和 3/3 回执。**Verify dual trust** 重新核验两份安装及三个摘要。仅显示 installed 但没有完整回执时，重试准备。Manager 重启后可以继续复核。**Discard candidate** 经二次确认只清理指定候选，不删除原代。若安装中断或原证书到期，后台会尝试清理未完成或已失效的候选。清理失败时恢复节点连接再重试。节点保留的独立公开 CA 记录在原安装移除后不能继续复核。

集群模式可在 `deploy/.env` 设 `HA_AUTO_PREPARE_TRUST=1` 后重建 Manager 容器。默认关闭。开启后，Manager 在启动和每分钟巡检时，为当前证书剩余有效期不超过六小时、仍在运行且未进入维护的集群准备候选。仅暂存并复核新凭据，不自动停服、激活或延长当前代。手工丢弃后，在该窗口仍可能重新生成。

#### 停服更换整组证书

1. 在旧代过期前安排维护窗口，准备并核对候选。在线准备也可调用 `POST /api/ha/trust-rotations/{current}`。若已执行单独的 PostgreSQL 重载，须先按下文恢复到第 0 步并核对没有未决回执。保留独立备份，迁走所有流量，停止外部任务与入口并确认旧客户端已断开。
2. 进入维护，选择整组停服，等待所有托管服务和 etcd 停止。保留工作区、数据卷和两代凭据，勿选择 **Remove HA runtime**。在证书区选择 **Check rotation candidate**，核对三份回执和新代有效期超过十分钟，选择 **Replace certificates while stopped**，确认后选择 **Confirm certificate replacement**。
3. Manager 重新验证三席原代、候选、双根摘要、运行编号和维护锁。提交切换后不可撤回。旧代逐席移除，最后一份回执到达时 SQLite 同一事务将已核验的候选登记为唯一运行代。候选记录退役，节点文件留给新运行代。未确认时保持隔离及维护，恢复 Agent 连接后刷新。Manager 会重试未完成的旧代移除，不能因页面超时当作成功。若恢复期间新代也已过期，保持停服且在退出维护后重新安装一套有效凭据。
4. 确认新代 ID 与原候选相符，复核证书后结束维护。对空白项目使用 **Create or resume private cluster** 续建，或依次启动原 etcd、主备、写代理、应用和网关。Agent 复用原工作区及原卷，在启动时复核文件归属和新证书。检查三成员 v3 读、复制、Patroni、客户端重新连接和私网路由。外置入口和任务单独更换信任链并核验，再恢复流量。此流程有停机窗口，不承诺所有服务在线无损换证。

带登录和 CSRF 的空请求体接口为 `POST /api/ha/servers/{id}/maintenance/{hold}/runtime/{run}/trust/{current}/{next}`。204 表示新代复核成功，服务仍停机。503 且错误码为 `HA_TRUST_HANDOFF_PENDING` 时可重试原请求。若两代疑似泄露，使用同一路径的 `DELETE` 显式授权整组停服并撤销两代，不能再晋升候选。只有原代时沿用 **Remove HA runtime**。撤销依赖托管端停服和重新建立信任根，无法物理擦除既有外部副本。

### 下发 etcd 证书

在已准备的 Server 下展开 **etcd mutual TLS and PostgreSQL TLS**。这是可选的节点文件操作。需要三台同代次、支持此功能的运行时 Agent。不会启动容器、修改现有项目、启用数据库切换或下发项目密钥。

1. 选择 **Install certificates → Confirm installation**。Manager 复核已分配资源、身份、项目密钥和渲染配置，并在发出私钥前探测三台 Agent。任一节点不支持时，先升级 Agent。每个 Server 同时只允许一个未清理的操作。
2. 下发使用已登记的双向 TLS 通道。每席收到 etcd 服务、成员通信、网关回连、Patroni 客户端和 PostgreSQL 服务端五对证书及私钥，以及四个公有根证书。PostgreSQL 使用独立的根证书和本席名称（`pg-a`、`pg-b`、`pg-c`），相关文件单独存入 `postgres/` 子目录。CA 私钥不下发。文件存入 Agent 项目根目录下的 `.ha-trust-<节点 ID>/<操作 ID>/`，目录权限 0700，文件权限 0600。请勿将该目录复制到其他节点或纳入普通项目备份。
3. Manager 逐席记录回读结果。只有三台都回读通过，且最终事务中节点代次和资源归属仍有效时，才会显示 **Installed**。断线后用 **Refresh certificates** 查询进度。**Recheck certificates** 检查证书用途、节点身份、密钥配对、有效期和摘要，不改写文件。重复下发已安装的一组时也只复核。
4. 使用 **Remove certificates → Confirm removal** 移除本次文件。此操作也可用于中止未完成的分发。失败或回执丢失时，Manager 会尝试清理全部三席。部分清理时请恢复原节点连接并选择 **Retry certificate cleanup**。清理前无法退役或再次签发。节点保留移除摘要以拒绝迟到的旧写请求。遇到未知文件、链接或目录身份变化时会拒绝清理，先核对原节点和目录归属。
5. 证书从签发前 5 分钟起有效，共 24 小时。集群模式的 Manager 在启动时及每分钟检查超时未完成的分发、待清理和已过期记录，只重试清理，不补发丢失的私钥。重新安装会生成新的信任根。移除文件无法撤销已复制的凭据。[停服换证与撤销](#停服更换整组证书)须在独立维护窗口执行。

### 启停三成员 etcd

**仅用于独立的实验 Server。** 此操作会在三台节点的工作目录内写入 etcd 数据。停止服务保留全部数据，非空工作目录会阻止普通清理、退役和释放分配。当前没有带数据退役功能。若只想验证安装，优先用下方的一次性隔离测试。不要对需要随后释放的分配执行启动。

1. 在每台运行时 Agent 上准备同版本的 Linux etcd 3.6.10 镜像。下面的构建脚本接受可信的静态 Linux 可执行文件，架构须与 Docker 服务端相同。也可用下方的 arm64 实验缓存。用 `--ha-etcd-image` 指定本机完整镜像 ID。旧 Agent 需先升级到带此功能的 Provisioner，原有自定义参数按[接入手册](managed-nodes.md)保留。

```bash
image=$(bash scripts/build-ha-etcd.sh /absolute/path/to/linux-etcd)
sudo ./scripts/install-supabase-node.sh start --runtime --ha-etcd-image "$image"
```

2. 私网由管理员预先配置。名称等于启动清单中的 `scope`，且只允许本次 Server 的服务接入。单引擎可以用内部 bridge，多主机需要互通的 internal、attachable overlay。不得在三台主机分别创建同名但互不连通的 bridge。Agent 不自动创建网络或拉取镜像，不发布宿主机端口。容器以 Agent 的 UID 和 GID 访问数据，etcd 和探测客户端各自只读挂载所需证书。
3. 在准备好的 Server 下，先完成[节点工作目录](#准备节点工作目录)和[证书下发](#下发-etcd-证书)。证书剩余有效期须超过 10 分钟。在 **etcd members** 选择 **Start etcd → Confirm etcd startup**。三席环境探测成功后才登记启动。Manager 收到三台确认，并由每台在私网上通过 mTLS 对三端执行 v3 线性一致读，确认集群 ID 相同、成员 ID 各异，才记录 **Running**。此处不启动 PostgreSQL 或应用，不开放业务流量。
4. **Refresh etcd** 读取最近记录。**Recheck etcd** 重新核实容器和三端仲裁。运行期间不自动重建容器，也不会因证书过期清除挂载。过期时仍允许停止。请在过期前[停服更换整组证书](#停服更换整组证书)。
5. **Stop etcd → Confirm etcd shutdown** 停止并移除本轮容器。无法确认时恢复原 Agent 后用 **Retry etcd shutdown**。Manager 启动时和每分钟会继续未完成的停止，或撤销已超时 90 秒的启动。重试只处理未确认席位。成功停止后可用新操作 ID 在原数据目录启动，旧操作不能再次写入。普通 **Recheck workspaces** 要求空目录，已有数据请用 etcd 的复核入口。Agent 安装脚本的 `stop` 只关闭 Agent，不能替代停止 etcd。

在仓库根目录运行隔离测试时，`$work` 指向[本机实验缓存](ha-lab.md)，本机需要已缓存的 arm64 PostgreSQL 镜像和对应 APK。此命令使用临时 Manager、三个回环 Agent、临时目录与独立网络，不操作已登记的 Server。

```bash
image=$(bash scripts/build-ha-etcd.sh "$work/etcd-3.6.10-r1.apk")
HA_DCS_TEST_IMAGE="$image" go test -tags=integration -count=1 -run '^TestAllocatedBootstrapFixture$' ./apps/manager/internal/httpapi
```

### JWT 身份与存量 HA 库升级

HA 新库由更新后的 Agent 在离线初始化期间执行 [JWT 兼容迁移](../../internal/hapgseed/jwt_claims.sql)。即使尚未启用 GoTrue，PostgREST 也能通过 `auth.uid()`、`auth.role()` 和 `auth.email()` 读取签名令牌中的身份信息。存在非空 `request.jwt.claims` 时只使用其中的字段，缺失身份不会沿用旧设置。未设置或清空 JSON 时支持旧版独立的 `request.jwt.claim.*` 字段。

已完成初始化的卷不会因 Agent 重启或检查而改写。升级存量库前确认可恢复备份，在当前可写主库的受信管理员连接中执行以下命令。通过受控连接设置或受保护的凭据文件提供连接信息，勿在命令行填写密码。

```bash
psql -X -w -U supabase_admin -d postgres -v ON_ERROR_STOP=1 -f internal/hapgseed/jwt_claims.sql
```

脚本会检查原有函数所有者和类型，只替换固定模板的旧定义，保留函数身份与已有 RLS 策略。事务内使用 authenticated 角色验证新旧格式，失败则回滚。自定义函数或 GoTrue 已迁移的函数若与检查不兼容，先复核定义，不要强制覆盖。等待备库回放后，使用不同用户的有效 JWT 检查实际 REST 查询和下单权限。

### 离线初始化 PostgreSQL 17

仅用于专用实验 Server。确认后会写入真实项目凭据和持久卷，不能从界面撤销或退役。此操作不接入业务流量，不创建 B、C 备库。

旧版仅含 etcd 证书的分配仍可复核原卷，但无法新建数据库。新建前请先停止 etcd，升级三席 Agent，移除旧证书后重新签发，再启动 etcd。重复点击安装只会复核旧证书。

1. 仅在 A 席配置初始化镜像。保留原来的状态目录、私有根目录和自定义参数。在可信仓库根目录构建，预先缓存 `public.ecr.aws/supabase/postgres:17.6.1.156`。下例沿用上一节的 etcd 镜像 ID。

```bash
seed_image=$(docker build --pull=false --network=none -q -f deploy/Dockerfile.ha-seed scripts/k3s/supabase-init)
sudo ./scripts/install-supabase-node.sh start --runtime --ha-etcd-image "$image" --ha-seed-image "$seed_image"
```

2. 保留初始化镜像及完整 ID，复核时必须相同。`--ha-seed-image off` 会关闭能力，不会删除数据。确认三席 etcd 正在运行且证书有效期还剩 10 分钟以上。在 **PostgreSQL 17 · Seat A** 选择 **Initialize PostgreSQL → Confirm initialization**。
3. Manager 复核三席后，仅向 A 席通过双向 TLS 发送数据库密码和 JWT 密钥。Agent 用标准输入交给禁用网络的临时容器。初始化容器只读挂载本席 PostgreSQL 证书目录，私钥副本只存于内存盘。SQL 与物理复制连接都使用 `verify-full` 校验 `pg-a`。专用账号 `ha_repl` 使用独立 SCRAM 密码执行 `IDENTIFY_SYSTEM`，结果须与 SQL 系统标识一致。该检查不创建复制槽或传输 WAL。初始化完成后 PostgreSQL 停机，独立只读容器核对系统标识。**Refresh initialization** 查看记录，**Recheck offline volumes** 从原卷重新验证。
4. 数据和配置分别保存在 Docker 命名卷 `<scope>-data-a` 和 `<scope>-config-a`。工作目录的 `pgdata` 和 `pgconfig` 仍为空，单独复制工作目录无法恢复。请一并保护两个卷、配置中的根密钥、Agent 工作目录和 Manager 的加密记录及解密密钥。
5. 若回执丢失，恢复原 Agent 和 etcd 后选择 **Retry initialization**。Manager 优先只读核对。Agent 已登记写入意图后，即使两个卷都丢失也不会重新建库。若写入中断且无法验证完成标记，请保留现场并人工检查，不要删除标记或清空卷。

本机隔离复现使用上述两个镜像、临时卷和私网。测试会模拟回执丢失，并在独立测试卷上移走完成标记。

```bash
HA_PG_SEED_IMAGE="$seed_image" HA_DCS_TEST_IMAGE="$image" go test -tags=integration -count=1 -run '^(TestAllocatedBootstrapFixture|TestLive)$' ./apps/manager/internal/httpapi ./internal/hapgseed
```

### 运行 A 席 Patroni

**仅供专用实验 Server 使用。** 先完成三成员 etcd 启动和 A 席离线初始化。此阶段只有一份数据库，不能承受 A 席故障。严格同步策略下，缺少同步备库可能导致提交等待。不要向应用开放入口。

1. 升级 Manager 和 A 席运行时 Agent。离线构建脚本使用[本机实验缓存](ha-lab.md)中固定的 arm64 依赖和 PostgreSQL 基础镜像，需要 Python 3、Docker 和原仓库。保留原来的 Agent 状态目录、项目根目录和其他自定义参数。下面的 `$image` 和 `$seed_image` 分别是前面使用的 etcd 和初始化镜像 ID。保留已绑定原卷的初始化镜像。

```bash
primary_image=$(python3 -B scripts/build-ha-primary.py "$work") &&
sudo ./scripts/install-supabase-node.sh start --runtime --ha-etcd-image "$image" --ha-seed-image "$seed_image" --ha-primary-image "$primary_image"
```

2. 在 **Patroni · Seat A** 选择 **Start Patroni → Confirm Patroni startup**。启动前要求证书剩余有效期超过 10 分钟，三席 etcd 复核成功，且原卷已正常关库。Agent 仅接管已核验的 A 席数据卷和配置卷。启动配置通过标准输入写入容器内存盘，Patroni 通过隔离网络的 HTTPS 8008 端口向同伴提供状态查询，成员校验证书。管理变更仅接受带凭据的容器回环请求，宿主机不发布端口。
3. **Refresh Patroni** 读取 Manager 保存的运行记录。**Recheck Patroni** 实时检查仲裁、容器归属、Patroni 主库状态和 PostgreSQL 的 TLS 会话、系统标识及恢复状态。复核不提交业务事务。Manager 重启后应重新复核。
4. 选择 **Stop Patroni → Confirm Patroni shutdown**。Agent 停止本轮容器，卸载后只读复核原卷。停机未确认期间禁止停止 etcd。恢复原节点后用 **Retry Patroni shutdown** 重试。证书过期后仍允许停机。若卷损坏或未正常关闭，请保留现场，不要清空数据或强制重建。若有备库，请先停止 B、C，再停 A 席 Patroni，停止 etcd 后才能更换证书。Agent 安装选项 `--ha-primary-image off` 仅关闭启动能力，不能代替停机。

在 arm64 本机执行以下隔离联调可验证两次接管。请把 `$scratch` 指向 Docker 可读写、空间充足且路径绝对的本地临时目录。测试使用随机分配、私网和临时卷。

```bash
TMPDIR="$scratch" HA_PG_PRIMARY_IMAGE="$primary_image" HA_PG_SEED_IMAGE="$seed_image" HA_DCS_TEST_IMAGE="$image" go test -tags=integration -count=1 -timeout 6m -run '^TestAllocatedBootstrapFixture$' -v ./apps/manager/internal/httpapi
```

### 克隆和管理 B、C 备库

Agent 在创建数据库卷与配置卷前先认领这对卷。只有首次认领并成功创建两个空卷才允许执行 `standby_clone`。再次启动走 `rejoin`，先检查卷归属、停库状态、PG17 控制文件、角色标记和密钥文件。遇到两卷被清空、部分初始化、恢复标记或旧主数据时会停止。请保留工作目录与两卷排查，勿删除认领记录。该流程不处理已分叉旧主的 pg_rewind。

仅用于独立实验分配。A 席是初始主库。B、C 以只读模式接收 WAL，禁用自动提升和读流量分配。严格同步模式下，停止最后一台可用同步备库可能阻塞提交。请先确认可以暂停写入。

1. 升级 Manager 和三席运行时 Agent。按[主库步骤](#运行-a-席-patroni)在各席准备同版本 Patroni 镜像、可互通的私网和独立磁盘。每个备库都需要完整数据库及 WAL 空间。以下命令在各自节点执行，变量为该节点的本地镜像 ID。保留各自的 Agent 状态、项目根目录和已有自定义参数。

```bash
# A 席，显式允许从当前主库向已登记的备库传递根密钥
sudo ./scripts/install-supabase-node.sh start --runtime --ha-etcd-image "$image" --ha-seed-image "$seed_image" --ha-primary-image "$primary_image" --ha-standby-image "$primary_image"

# B、C 席分别执行，不需要初始化镜像
sudo ./scripts/install-supabase-node.sh start --runtime --ha-etcd-image "$image" --ha-standby-image "$primary_image"
```

2. 确认三成员 etcd 及 A 席主库运行正常，证书有效期还剩 10 分钟以上。在 **PostgreSQL standbys** 下选择 **Start standby B → Confirm standby B startup**，确认成功后同样启动 C。首次启动时 Manager 先探测目标，再通过双向 TLS 从 A 获取当前 `pgsodium_root.key`，仅在内存中转交给指定 Agent。该 Agent 同时接收数据库管理员密码以运行本机 Patroni。主备复制使用单独的 `ha_repl` 账号，强制验证 `pg-a` 证书。浏览器和 Manager 的运行记录都不接收根密钥。
3. Agent 在本席的 `<scope>-data-b` 和 `<scope>-config-b` 命名卷上通过 `pg_basebackup` 进行物理克隆，C 席后缀为 `-c`。启动完成前将核对数据库标识、只读恢复状态和来自 A 的流复制。**Recheck standby B** 或 **Recheck standby C** 会重新检查根密钥摘要、数据库标识、只读状态、TLS 复制连接及回放是否暂停。页面显示的运行记录不保证复制零延迟。
4. **Stop standby B → Confirm standby B shutdown** 会移除本轮容器并保留数据。两席都停止后才允许停止 A。待确认时恢复原 Agent，选择 **Retry standby B shutdown**。证书过期后仍可停机。务必在停机确认后再使用 `--ha-standby-image off`。
5. 再次启动会核对原卷、完成标记、根密钥及正常停机状态。首次克隆限时 75 秒，适用于小型实验数据库。克隆中断、卷丢失、主库 WAL 已被回收或身份不符时请保留原卷和工作目录，人工检查。当前不自动删除数据、重新克隆或切换主库。

使用上一节的本地隔离测试环境，以下命令会创建临时一主两备，写入测试记录，暂停并恢复 C 席回放，然后重启复测。不要把测试卷作为正式备份。

```bash
TMPDIR="$scratch" HA_PG_STANDBY_IMAGE="$primary_image" HA_PG_PRIMARY_IMAGE="$primary_image" HA_PG_SEED_IMAGE="$seed_image" HA_DCS_TEST_IMAGE="$image" go test -tags=integration -count=1 -timeout 10m -run '^TestAllocatedBootstrapFixture$' -v ./apps/manager/internal/httpapi
```

### 计划切换和回切

仅在专用实验分配上操作。三席必须在线，使用同一版本的 Manager 和运行时 Agent。旧版仅提供回环状态接口的实验容器应先按原版本有序停机，升级后再从原卷启动。先暂停写入并确认连接可重建。新切换要求证书剩余有效期超过 10 分钟，请预留充足时间回到 A。证书过期会阻止复核和回切，未回到 A 时停机保护仍然生效。

1. 在 **Planned switchover** 中选 **Switch to B** 或 **Switch to C**，核对节点后选 **Confirm switch**。Manager 检查三席角色、系统标识、仲裁和复制链路。仅目标备库临时获得候选资格。严格同步模式会临时排除另一备库的同步资格，等待目标进入同步状态并回放到交接前采样的 WAL 位置。此阶段提交可能阻塞。
2. 旧主退出竞选后，系统要求三席时间线一致、两条复制流使用 TLS 且身份匹配、没有计划重启。提交切换前再次核对原主的系统标识、主库角色和禁选状态，再由 Patroni 执行指定目标的计划切换。Manager 等待新主可写、另外两席均以只读恢复模式从新主接收 WAL，并恢复非主库的禁选标签。用 **Recheck roles** 重新检查。原主库记录 ID 继续用于管理这组三席。
3. 若三席都已完成计划切换，但 Manager 在保存结果前退出，重启后的清理任务会按分钟重查待确认记录。未释放的执行租约到期后才会检查，维护期间跳过。只有三席都持有同一操作 ID、相同 epoch 的完成记录，且实时角色、复制链路和禁选状态均符合目标，Manager 才补记完成。此过程不重发切主、修改标签或补写节点完成记录。旧版 Agent 无法提供确认，或任一席不满足条件时，保留待确认状态。
4. 返回待确认状态时先恢复连接，刷新页面。选择 **Retry switch to …** 会先查实际角色。若目标已接管，只完成剩余检查和配置。**Cancel pending switch** 仅在原主仍持有写权限且三席角色一致时可撤销。Manager 意外退出后，未释放的操作租约最长保留 4 分钟。不要自行提升其他成员、删除运行记录或清理卷。
5. 选择 **Return to A** 并确认，待 A 恢复为主库后才可按原顺序停机或再切换到另一席。切换中以及 B、C 任一为主库期间，原有固定角色的停机和复核操作受保护。

写端点查询仅返回当次核验的内部主机名和端口，交接未确认时拒绝返回。默认仅开放容器内管理连接和私网物理复制。可另行启用[私网双写入口](#私网双写入口)。不会发布宿主机 SQL 端口或处理原主失联时的强制接管。

在上一节的测试命令中增加环境变量 `HA_PG_SWITCH_TEST=1`，超时改为 `-timeout 12m`。两轮依次执行 A → B → A 和 A → C → A，重开 Manager，按实际主库写入并在两台备库读取。第二轮还会模拟候选席及旧主席回执丢失。

### 私网双写入口

在分配清单里选定的两个节点分别运行 Envoy。两条路径指向同一可写库。入口在分配专用的内部网络中监听 5432，别名按席位取 `writer-a`、`writer-b` 或 `writer-c`。清单中预留的宿主机端口不会被发布。适用于隔离实验，请勿把非受信容器接入该网络。

1. 准备三席 Agent 及本地 Envoy 镜像。使用本版本下发的新 PostgreSQL 证书，其服务端名称包含三个入口别名。旧版仅含 `pg-<席位>` 的证书仍可用于原流程，启用入口前请按原顺序停机并重新下发证书。
2. **在三席启动 Patroni 前**都启用写代理选项，包括不运行 Envoy 的数据库节点。沿用备库步骤中各自的参数、根目录和身份。以下命令假设各节点已有镜像，脚本不会自动拉取。启用后，每台数据库的临时访问规则允许专用私网内的 `authenticator` 以 TLS 和 SCRAM 连接 `postgres`，包括直接连接数据库。远端管理员 SQL 仍然关闭。

```bash
writer_image=$(docker image inspect --format '{{.Id}}' envoyproxy/envoy:v1.39.6)
# A
sudo ./scripts/install-supabase-node.sh start --runtime --ha-etcd-image "$image" --ha-seed-image "$seed_image" --ha-primary-image "$primary_image" --ha-standby-image "$primary_image" --ha-writer-image "$writer_image"
# B、C 分别执行
sudo ./scripts/install-supabase-node.sh start --runtime --ha-etcd-image "$image" --ha-standby-image "$primary_image" --ha-writer-image "$writer_image"
```

3. 启动 A 和两台备库。确认三席证书剩余有效期超过 10 分钟，在 **Private writer proxies** 中依次选择 **Start proxy A → Confirm proxy A startup** 和另一规划席位的启动操作。两个入口独立启停。启动时 Agent 检查代理的私网、镜像和挂载，并确认三席均允许预定的 TLS 连接，避免切换后才发现候选库未启用该选项。Envoy 仅挂载公开的 PostgreSQL CA，使用 HTTPS 探测各席 Patroni 的 `/primary`，管理端口仅监听容器内回环。
4. **Recheck proxy A** 复核唯一健康目标，并从本席数据库容器经该入口发起 `sslmode=verify-full` 连接，检查实际服务器地址、恢复状态和读写模式。复核不写入数据。计划切换后用相同别名重新连接并逐个复核。现有会话可能断开，客户端需自行重连并核对在途事务。切换待确认期间禁止新启或复核代理，允许停代理。
5. 选择 **Stop proxy A → Confirm proxy A shutdown**，再停止另一入口。代理未清理完毕时禁止停止任何备库。若关停未确认，恢复原 Agent 后重试。要撤销私网 SQL 权限，先回到 A 并按顺序停掉全部数据库，再在三席用 `--ha-writer-image off` 更新 Agent，随后重启数据库。仅停止 Envoy 不会改变运行中的 PostgreSQL 访问规则。

全部规划入口运行后，在 **Private writer proxies** 中选择 **Check all routes**。Manager 会按席位顺序逐一检查代理和数据库连接，并再次检查切换状态与代理身份。仅在全部通过时显示核对时间、当前主库席位和不含口令的 libpq 参数。以下示例适用于 A、B 两个入口，客户端另需配置私网 DNS、集群 CA、数据库和凭据。

```text
host=writer-a,writer-b port=5432 sslmode=verify-full target_session_attrs=read-write
```

首选地址无法连接时，libpq 可以在新建连接时尝试后续地址。连接断开后仍需应用重新连接并确认事务结果。任一代理被移除时，整组核对将失败，即使另一个入口仍可写。

在上一节隔离测试的环境变量中再加入 `HA_WRITER_IMAGE="$writer_image"`，并使用 `-timeout 15m`。测试在临时数据库内授予 `authenticator` 对标记表的插入权限，从 C 经两个入口提交不同标记，再核对两台备库。保留镜像变量并改用 `HA_PG_SWITCH_TEST=0` 可单独复测一条入口下线后的写入和数据库重启后的权限撤销。托管应用接入见下节，跨机路由及业务客户端连接池恢复仍待单独验收。

### 按节点查看应用日志计数

Functions 在 JSON 日志中提供项目内唯一的 `log_event_id` 时，管理页同时显示可读席位的去重合计。建议每个事件使用独立 UUID，重发同一事件时复用。一次请求的多条日志不能共用同一标识。每次查询每席最多比较 100 个标识，Agent 仅发送摘要，Manager 按席位顺序合并，页面仍保留各席原计数。超出上限会提示。没有标识、标识超过 256 字节或旧 Agent 返回的行按原数计入。相邻查询之间不累计。

默认关闭。在运行时节点安装或更新时，沿用既有参数并显式设置 `--ha-apps on --ha-app-logs on`，重启 Agent 沿用上次配置。新建应用副本才会使用 Docker local 日志驱动，每个副本按 1 MiB、最多两个文件轮换。原始日志可能包含请求或函数打印的敏感信息，启用前核对代码和节点访问权限。开关不会重建已有容器。关闭时先按维护流程停网关与应用，再设置 `--ha-app-logs off` 并重建应用，否则已有容器仍会记录日志。

在 **Private applications** 中点击 **Check log counts**。Manager 并发请求各席位，仅展示每个服务近 10 分钟内每个副本最后 50 行的合计。警告和错误按 JSON 的 level、severity 或行首级别识别，未识别的行只计总数。重复查询的窗口会重叠。没有完整计数的席位显示不可用，不能当成零错误。原始文本不会传给 Manager。此功能不提供完整日志审计。

### 在新实验集群启用 Auth、Storage 和 Supavisor

默认仍启动 PostgREST 和 Functions。新建实验集群时可在安装命令里选择服务。下例的端点、桶名和区域需要替换为本地实际值。

```sh
bash scripts/install-supabase-manager.sh --mode cluster \
  --ha-app-services auth,storage,supavisor \
  --ha-storage-s3-endpoint https://objects.internal:9000 \
  --ha-storage-s3-bucket ha-objects --ha-storage-s3-region us-east-1
```

重装默认继承已保存的配置，修改时加 `--force`。关闭附加服务可用 `--mode cluster --ha-app-services off --force`。不要在 Manager 命令行填写 S3 访问密钥。也可在 Manager 的 `deploy/.env` 内按需启用附加服务，重建 Manager 使配置生效。该开关作用于此 Manager 后续新启动的应用席位。各席实际副本数及连接池按已分配方案执行。三台节点均需升级 Agent、启用写代理和 `--ha-apps on`，并预先缓存所选镜像。

```dotenv
HA_APP_SERVICES=auth,storage,supavisor
HA_STORAGE_S3_ENDPOINT=https://objects.internal:9000
HA_STORAGE_S3_BUCKET=ha-objects
HA_STORAGE_S3_REGION=us-east-1
```

- Auth 使用 `supabase/gotrue:v2.199.0`，私网路由为 `/auth/v1/`。隔离实验使用邮箱密码注册并自动确认邮箱，禁止对公网开放。
- Storage 使用 `supabase/storage-api:v1.98.7`，私网路由为 `/storage/v1/`。使用能从项目隔离网络访问的共享 HTTPS S3 服务，要求支持 path-style 和签名 HeadBucket。每个节点用 `--ha-storage-env-file /绝对路径/storage.env` 指定权限为 0600 或 0400 的独立文件。文件只放上述三个 S3 设置和 `HA_STORAGE_S3_ACCESS_KEY_ID`、`HA_STORAGE_S3_SECRET_ACCESS_KEY`。使用自签 CA 时可额外指定 `HA_STORAGE_S3_CA_FILE` 的绝对路径。不要将密钥写入 Manager。三席必须使用相同端点、桶及区域，配置不符会阻止启动。
- Supavisor 使用 `supabase/supavisor:2.9.5`。新种子创建专用元数据角色，旧种子需先[检查并升级数据库角色](ha-app-service-upgrade.md)。席位 A 的第一个实例为 `supavisor-a-1`，用户名为 `authenticator.<Server ID>-a-1`，会话端口 5432，事务端口 6543。租户按席位与序号分开。元数据与数据库上游验证 TLS，客户端入口仅限隔离私网。

启用的附加服务需要与 PostgREST 和 Functions 同席，并选择直连写代理的连接预算。已运行的应用保留原有服务集合。变更设置前应先按下文排空网关并停止对应应用。旧记录仍可按原配置清理。未配置共享对象存储时，可只启用 `HA_APP_SERVICES=auth,supavisor`。

入口支持[按实例和席位限制并发、排队超时及应用探测](ha-edge-admission.md)。双入口分别计数。

独立部署且全部副本由同一主机管理的共享池，参见[共享租户入口维护](ha-pool-maintenance.md)。

### 运行中分批扩缩容

手动调整默认可用，也可显式启用[按入口负载自动调整副本](ha-autoscale.md)。

仅适用于启用托管 HA Edge、已有两个或三个本席网关且函数版本一致的项目。所有流量必须经受管入口，直连旧网关的连接无法由该入口排空。

1. 在 **Private applications → Private HTTP gateways → Scale running replicas** 选择各席 PostgREST 和 Functions 的目标副本数，每项从 1 到该席预留上限。核对当前数、目标数和入口数，选择 **Review scaling → Start scaling**。
2. Manager 在首次排空前搜索可行顺序。可能先扩容某席再缩减其他席。每步都要满足剩余服务最低在线数，最终配置还须能够移除任一席。整批无安全顺序时拒绝执行。预留容量不随缩容释放。
3. 每次只排空一个席位，复核其余网关后重建该席应用与本席网关。原函数版本保持不变。入口确认健康后恢复转发，随后继续下一席。不要同时手工停服或发布。
4. 发生断连或失败时，先恢复 Agent 和入口，再重新打开 **Scale running replicas**，复核原目标后选 **Resume scaling**。已完成的席位会按新网关 ID 复核。不要手工清除排空标记。进行中的批次阻止更换函数版本。

接口 `GET /api/ha/servers/{id}/scale-batch` 返回入口数量 `edgeCount` 和待续请求 `pending`。向同一路径 POST 时按 A、B、C 顺序提交全部参与席位，含未改变的席位。每项包含 `seat`、原网关 ID `gateway`、`rest` 和 `functions`，外层包含 `edgeCount` 与 `seats`。完成返回 204，续作时应原样提交 `pending`。

### 托管私网应用副本

单席启动时可以分别选择 PostgREST 和 Functions 数量。未指定时沿用该席位的预留数量。自定义启动使用 `POST /api/ha/servers/{id}/apps/{seat}/replicas`，例如提交 `{"rest":2,"functions":1}`。两项均须为正整数，且不得超过各自预留上限。缩小实际数量后仍保留原资源预留。Auth、Storage 和 Supavisor 继续沿用原服务计划。

使用单席接口时，同一席位重复提交相同数量会复核当前运行记录，提交不同数量会返回冲突。要调整正在服务的席位，先确认其余席位有足够容量，排空该席流量，停止引用该应用的私网网关，再停止应用并按新数量启动。复核应用和网关后再恢复流量。滚动发布会保留被替换应用的实际数量。批量启动会复核已有席位，新席位按原预留数量启动。

在 **Private applications** 选择 **Start or verify apps**，核对目标节点后确认。批次按席位顺序执行，已运行的席位只复核。Manager 在批次内固定已选函数的名称和摘要，新启动时在写事务中再次校验。最后检查全部应用和写入口。任一席失败即停止后续操作，已启动席位保持运行。刷新列表检查每席状态，处理待清理记录后可重复提交。此操作不创建网关、不切流，也不滚动替换已运行的函数。


仅用于隔离实验。先按上节启用私网写代理。在要运行应用的节点上，沿用原节点安装参数并加上 `--ha-apps on`，保留运行时、etcd、备库和写代理支持。首次安装默认关闭，更新时沿用原值。每台应用节点的 Docker 需已具备以下镜像，Agent 不自动拉取。

- `postgrest/postgrest:v14.12`
- `supabase/edge-runtime:v1.74.0`
- `supabase/postgres-meta:v0.100.1`，用于容器内网健康检查

1. 确认三席数据库及规划的全部写代理已启动，证书剩余有效期超过十分钟。选择一个席位启动应用，可选没有写代理的 C 席。该席的 PostgREST 和 Functions 计划副本数都必须至少为一。Manager 会先复核全部写代理。
2. 从项目私网检查副本。以 C 席为例，`http://rest-c-1:3000/` 使用 public schema 和 anon 角色，`http://functions-c-1:9000/health` 返回 ok。编号从 1 开始。Agent 按计划设置 PostgREST 连接池，通过 verify-full TLS 连接可写入口。没有宿主机端口映射。Edge 默认仅提供健康检查，可按下节选择私网函数。
3. 计划切换后重新复核应用，再用已授权的表确认能读取新主库提交的数据。复核逐个检查容器身份和 HTTP 健康，不证明业务事务已完成。Manager 重启后可继续管理原记录。
4. 先停所有席位的应用，再停代理和数据库。停止回执丢失时恢复原 Agent 后重试，确认前禁止删除代理。即使关闭 `--ha-apps off` 或证书过期，仍保留停止路径。关闭开关不会主动删除容器。

数据库口令和 JWT 密钥仅随启动请求下发。PostgREST 运行时使用容器环境变量，拥有 Docker 管理权限的人可以读取这些值。不要共享完整的容器检查输出。

在上节联调命令中加上 `HA_APP_TEST=1`，超时改为 `-timeout 20m`。使用 `HA_PG_SWITCH_TEST=1` 验证计划切换和回切，设为 0 则在 C 席逐个核对两个 REST 和两个 Edge 副本。仅在临时测试库中向 anon 授予标记表读取权限。

### 私网函数版本管理

仅在隔离的 HA 实验 Server 上运行经过审核的代码。函数可以访问项目私网。新启动的业务函数要求有效的项目 HS256 Bearer JWT，健康路径保持免鉴权。请勿发布公网端口或在源码里填写密钥。单机项目原有 ZIP 发布流程不变。

1. 在已准备的 Server 下打开 **Private Edge Functions → Manage versions**。填写函数名，选择 UTF-8 `index.ts`，可一次选入最多 15 个同目录 TypeScript 模块。总上限 16 KiB，多文件版本按文件名字节和源码字节之和再加 5 字节头及每文件 2 字节分隔符计算。函数名只用小写字母、数字和中间连字符，最长 63 个字符，保留 `health` 和 `main`。模块文件名由 1 至 63 个英文字母、数字、下划线或非首位的连字符加 `.ts` 组成。使用显式相对导入，例如 `import { reply } from './reply.ts'`。不支持 ZIP、子目录或项目环境变量注入。先升级所有应用 Agent，旧版本会拒绝多文件制品。以下示例可命名为 `echo`。

   ```ts
   Deno.serve(async request => new Response(await request.text()))
   ```

2. **Upload version** 只暂存。每个 Server 最多保存 64 条版本记录，同名同内容重复上传复用原记录。Manager 用主密钥加密保存，按 Server、名称和制品 SHA-256 绑定。单文件保留原源码摘要，多文件按文件名排序后统一计算摘要。修改辅助模块也会产生新版本。列表只返回元数据。上传成功不代表代码已编译或能处理请求。
3. 若已运行，先停托管网关，再停止该 Server 所有应用席。选择 **Select version** 并确认。每个名称只能选择一个版本，最多同时选择 8 个函数。若其他管理员已改变选择，请刷新后重试。应用启动中、运行中或停止未确认时，可以继续上传，普通选择操作仍锁定。已运行版本的逐席替换见下文。
4. 重新启动应用和网关。Manager 在启动时通过节点 mTLS 下发选中源码，Agent 按摘要验证并只读挂载。可从同一私网向 `http://managed-gateway:8080/functions/v1/echo` 发送带 `Authorization: Bearer <JWT>` 的 POST 并检查返回内容。健康入口只检查运行时，不能代替对业务函数的调用。
5. 回滚时按第 3 步停机并选择该名称的历史摘要。选择 **Disable** 停用该函数。变更都在下次启动时生效，中间有服务中断。未选择函数时只保留健康入口。

6. **Delete version** 只用于未选中的版本。核对名称与摘要再确认删除。该操作释放 Manager 的历史配额，删除后如需回滚到此版本，需要重新上传相同源码。已选择的版本不能删除。

多文件请求示例。将两个文件一起提交到该 Server 的 functions 接口，版本选择与回滚沿用上述步骤。

```json
{
  "name": "echo",
  "files": {
    "index.ts": "import { reply } from './reply.ts'; Deno.serve(reply)",
    "reply.ts": "export async function reply(req: Request) { return new Response(await req.text()) }"
  }
}
```

#### 按席位更新已有函数

上传到 `POST /api/ha/servers/{id}/functions` 时带上 `Prefer: return=representation`，成功后会收到含 `operationId`、`sha256` 和创建时间的版本回执。重复上传同一已存版本复用原回执。默认仍返回 204 和 `X-Operation-ID`。上传成功只表示已保存制品。

托管入口可在 **Review seat versions → Review managed rollback** 核对当前目标、上一版摘要和全部网关，确认后逐席回退。调用 `POST /api/ha/servers/{id}/functions/rollback-batch` 时，`expected` 指向当前目标摘要，`batch` 使用托管发布参数并指定上一版为目标。仍在使用上一版的席位会跳过应用重建。若新应用已启动但网关未恢复，先恢复该网关。回滚响应丢失时先刷新，若已选回上一版，使用 **Review managed rollout** 继续恢复。

仅适用于已启用 JWT 且全部应用状态为 running 的实验 Server。新增函数、停用函数和旧版应用升级仍按上面的完整停机流程。**默认全席路由下，整个逐席更新期间托管网关不可用。** 已启用仅本席路由时，改按下节逐席恢复。默认模式下， 先迁走外部流量，停止所有托管网关，并确认没有数据库切换。直接访问应用的客户端需由操作方自行隔离。

1. 上传同名新版本。在 **Manage versions → Review seat versions** 查看每个应用的实际版本。核对现有摘要和新摘要后点 **Set target** 确认。本次只改变后续启动的目标，现有进程不变。
2. 在 **Private applications** 每次只停止一个旧席位，等到停止确认，再启动同一席位。核对应用健康和实际函数调用后，刷新版本列表，再继续下一席。中断后先刷新状态。旧席位仍引用的密文受保护。
3. 若需要回退，重新选择原摘要为目标，只重启与目标不一致的席位。混合版本期间不能再引入第三个版本。默认模式下，所有席位复核一致后才能重启托管网关，复核请求后恢复外部流量。

#### 中断后找回发布进度

在 **Manage versions → Review seat versions** 查看 **Last rollout**。即使全部应用已停，仍可查看最后一次设置目标时记录的席位、前后版本和建议操作。记录与目标版本在同一事务中写入。`GET /api/ha/servers/{id}/functions/seats` 的 `rollout` 字段提供相同信息。

- 先刷新状态。切主、应用或网关操作未确认时先对账，避免重复启动。
- 仍在旧版本的席位先从上游摘流，等待本席网关停止，再更新应用。缺失席位需要先确认仍在部署计划内。恢复本席网关前复核应用版本，恢复上游流量前验证真实请求。
- 同一发布反向回退会保留缺失席位及原有本席网关的恢复提示。保留要回退的制品。普通停机改选版本会清除记录，新一轮发布会更新记录，数据库主运行实例结束后不再展示旧记录。

提示根据 Manager 已保存的状态计算，不能确认实时健康。查看进度不会自动执行操作。升级前已中断的发布没有历史快照。

#### 发布期间安全排空一个本席网关

1. 设置函数目标时保留至少两个运行中的本席网关。在 **Review seat versions** 查看待替换的席位，先在外部负载均衡中移除该席，确认剩余入口可承载流量。
2. 选择 **Drain gateway on A**，核对目标摘要，再选择 **Traffic moved, drain gateway**。Manager 探测其他本席网关，至少一席通过后，在同一事务中核对目标版本、网关身份、切主状态以及发布时记录的网关是否仍全部运行。确认后才提交停止意图，调用 Agent 排空 Envoy 并停止网关。应用保持运行。
3. 未收到回执时先刷新。已进入 stopping 的记录由 Manager 对账重试。确认停止后重启该席应用，检查版本，恢复本席网关，再通过真实请求验证并恢复上游转发。原先记录的网关缺失时，下一席的受保护排空会被拒绝。

接口为 `POST /api/ha/servers/{id}/functions/drain/{gateway}/{name}/{target}`，使用网关运行 ID 和完整目标 SHA-256，带登录及 CSRF，空请求体，成功返回 204。该保护仅用于此发布操作。普通 **Stop gateway** 仍用于维护和清理，不能与逐席发布并发操作。探测不保证剩余容量，也不修改外部负载均衡。

#### 恢复已排空席位的应用和网关

仅在上述受保护排空已完成后使用。上游继续隔离该席，刷新 **Review seat versions**，选择 **Resume rollout on A**，核对目标摘要，选择 **Resume this seat**。普通停止或升级前的历史记录没有受保护排空 ID，仍按手工流程恢复。

Manager 先解密核验目标制品，并检查另一席网关。事务核对原网关 ID、已停止状态、目标版本、当前数据库运行实例及切主状态。只有原网关记录的旧应用可被停止。随后按固定版本集启动或核验替代应用，按该应用快照恢复本席网关。成功后仍须测试业务请求，再人工恢复上游流量。

- 接口为 `POST /api/ha/servers/{id}/functions/resume/{gateway}/{name}/{target}`，沿用登录和 CSRF，空请求体。使用 `rollout[].drainedId` 和完整目标摘要，成功返回 204。
- 中断时保持上游隔离，先刷新。停止未确认时等待对账。应用已停时可以继续启动，替代应用已运行时仅重新核验。网关已恢复时排空 ID 清除，不重复执行。目标变更会使旧 ID 失效。
- 此操作不会自动触发下一席。没有健康同伴、发生切主或制品不匹配时，先核对现场再决定恢复路线。

#### 在隔离维护窗口连续发布

仅用于上游已从所有列出的席位移走流量的维护窗口。若仍需本集群持续对外提供服务，使用前面的单席流程。

1. 设置目标后，在 **Review seat versions → Review isolated rollout** 查看函数摘要及全部席位。两到三个席位均须使用本席网关。先确认上游隔离，再点 **All traffic isolated, start rollout**。
2. Manager 固定目标版本集、数据库运行实例及所列网关 ID。若上次留下一个已排空的席位，先恢复它，再按 A、B、C 顺序处理其他旧版本。每次都会重读记录并复核存活网关。已在目标版本的席位只做验证。
3. 任何一步未确认都要保持上游隔离。等待停止对账完成，刷新后重新审阅当前网关 ID 并确认。先前已完成的席位不会回退。无健康同伴、多个网关缺失或普通维护停机时先人工核对。全部通过后测试业务请求，再恢复外部流量。

`POST /api/ha/servers/{id}/functions/rollout-batch` 使用登录与 CSRF，JSON 包含 `name`、`target`、`isolated: true` 以及按席位排序的 `seats` 数组。每项含 `seat` 和 `gateway`，已排空席位使用原 `drainedId`。成功返回 204。隔离由调用方确认，Manager 不操作外部负载均衡。关闭页面或请求超时后不要盲目重复提交。

#### 可选的托管私网上游与在线逐席发布

此模式仅适用于同一个隔离 Docker 网络内的单个实验 Server。网关必须全部使用本席路由。新增的 ha-edge 只代理 `/rest/v1/` 和 `/functions/v1/`，没有公网鉴权或 TLS 终止。不要发布端口。不要将其作为生产高可用入口。

1. 用单独的持久目录作为 `HA_EDGE_STATE`。宿主机目录应属于容器用户 UID 10001，权限 0700，文件系统须支持 Unix 套接字和文件锁。设置 `HA_EDGE_SERVER` 为 32 位 HA Server ID，`HA_EDGE_SEATS` 为 AB、AC、BC 或 ABC，须与本次全部应用席位一致。确认外部网络 `sbi-ha-$HA_EDGE_SERVER` 已存在，节点能通过该网络访问所有 `managed-gateway-<小写席位>:8080`。
2. 在原有 Manager 配置上叠加 `deploy/docker-compose.ha-edge.yml`。例如从仓库根目录执行 `docker compose -f deploy/docker-compose.yml -f deploy/docker-compose.ha-edge.yml config --quiet`，核对通过后使用相同的文件参数构建并启动 manager 和 ha-edge。只读挂载供 Manager 连接控制套接字，ha-edge 持有唯一写锁。单机默认 Compose 不加载此文件。
3. 将项目私网内的所有请求切到 `http://ha-edge:8080`，确认两条业务路径正常。直接访问旧网关、共享 DNS 或应用的请求不受控制。发布期间不要并行执行手工维护或其他发布。
4. 在 **Review seat versions → Review managed rollout** 核对席位和摘要，再选 **Start managed rollout**。Manager 按计划最低可用数核算移除目标席后的网关、PostgREST、Functions 和已运行的 Auth、Storage、Supavisor。一个运行中本席网关计 1，应用按核验快照的副本数计。默认三项最低各 2，只有两个单副本席位时拒绝在线摘流。
5. 上游先实际探测其他席的两条 HTTP 路径，再持久化摘流标记，停止向该席发送新请求，等待已有请求结束。Manager 再次检查同伴，调用原有受保护排空及恢复流程。替换后复核各入口，上游直连新席两条路径均返回 200 才恢复转发。
6. 失败时保留现场。排空超时或丢回执后，检查 `HA_EDGE_STATE/<server-id>.held` 和席位记录，不要手工删除标记。修复后刷新并重新审阅托管发布。已完成替换但仍隔离的席位也可重新核验并恢复。应用未被替换时继续原目标发布。不要在未对账时切换模式。

在线请求使用同一 `/functions/rollout-batch` 接口，改传 `managed: true` 与 `isolated: false`，两种模式互斥。容量检查依据副本计数，不能推算可承受的实际 QPS。上游默认在可用席位间轮询，写入不自动重放。可按需启用[自动调整应用副本](ha-autoscale.md)。单入口仍是单点。

#### 持续健康检查与双入口

每个入口启动时并行探测各席的 `/rest/v1/` 和 `/functions/v1/health`，两项均须返回 200。之后每 2 秒安排一轮，单轮超时 3 秒，轮次不重叠。首次成功即可接流，失败立即摘除，结果超过 8 秒也停止转发。失败或过期后连续两次成功才恢复。发布期间的持久摘流优先，健康恢复不会自动取消维护。无可用席位时业务路径和 `GET /readyz` 都返回 503。就绪仅表示至少一席可接流，不代表满足发布容量。

1. 先完成单入口准备，另设独立持久目录 `HA_EDGE_SECOND_STATE`，与首个目录的所有者和权限相同。两个目录不能共用。依次叠加以下文件，先检查合并配置，确认后再按原部署流程启用这三个服务。

   ```sh
   docker compose -f deploy/docker-compose.yml \
     -f deploy/docker-compose.ha-edge.yml \
     -f deploy/docker-compose.ha-edge-pair.yml config --quiet
   ```

2. 私网负载均衡应分别检查 `http://ha-edge:8080/readyz` 和 `http://ha-edge-second:8080/readyz`，只将流量交给健康入口。共享 DNS 名 `ha-edge-pool` 仅用于发现，不能保证客户端自动换地址。两个容器位于同一故障域，宿主机故障仍会同时影响两者。不要自动重放结果未知的写请求。
3. 管理页发布确认框应显示两个入口。API 请求增加 `edgeCount: 2`。单入口使用 1，兼容旧客户端省略。Manager 先独占两个控制会话，两个入口都确认排空后才允许停止后端。任一控制端失联时停止推进，保留已完成的操作，禁止降级为单入口继续发布。
4. 丢回执后检查两个目录的 `<server-id>.held`。只有一方有标记时，恢复连接后刷新并重试，Manager 会按该席位继续对账。若标记指向不同席位，必须先隔离外部流量，查明两边状态和发布记录，不要强行清除标记。

#### 函数鉴权与升级

- 先更新 Manager 和相关 Agent。升级前已启动的应用保留原有鉴权行为，不能假设已受保护。先停所有网关和应用，再启动应用和网关。无需重新选择版本。管理页会在运行席位标明是否要求 JWT。同一集群不能混用两种运行模式。
- 在 **Manage versions → Get temporary JWT** 再次输入管理员密码，获取有效期五分钟的项目级 anon 令牌。此令牌也能访问该项目其他授予 anon 的资源。关闭窗口只清除显示，不撤销已复制的令牌。不要记录令牌或放入 URL。测试时先确认无令牌调用返回 401，再使用有效令牌调用。接口不返回签名密钥或 service_role 密钥。
- 验签在 Edge 主分发器完成，经网关和直连均生效。检查 HS256 签名、角色、过期时间及可选的签发与生效时间。身份令牌需要 authenticated 角色和受众以及非空 sub。项目 anon 与 service_role 令牌使用 supabase-manager 签发者。业务代码仍需执行自身的访问控制。分发器使用容器环境变量取得签名密钥，不把密钥注入用户 worker，但 Docker 管理员能读取。私网仍需隔离。

Manager 退役 Server 时清除该 Server 的版本记录。删除历史版本时不会直接修改运行中的节点。节点在项目根目录的 `.ha-functions-<serverID>/` 暂存已下发的明文源码。每次停止应用（含逐席替换）时，Agent 在本机确认该 Server 的最后一个 Functions 容器已移除，并核对其他托管容器未挂载该目录，再回收可校验的历史源码和模块。回滚时从 Manager 重新下发。Docker 清单读取失败时重试停止操作。损坏文件、异常链接及无法确认来源的文件保留供人工核对。保护节点磁盘与备份。

在下一节网关测试的环境变量中加入 `HA_FUNCTION_TEST=1 HA_PG_SWITCH_TEST=0`，可在临时集群复测两个版本的上传、选择冲突、真实调用、回滚与停用。

### 托管私网 HTTP 网关

在 **Private applications → Private HTTP gateways** 选择已有运行中应用的席位。该节点需开启 `--ha-apps on`，本机 Docker 已缓存 `envoyproxy/envoy:v1.39.6`。沿用项目的隔离私网，无需另行启动下一节的手动网关。每个运行中应用席位可独立托管一个网关，最多三个。先启动所有计划使用的应用席，再逐席启动网关。升级前的单网关保留原身份和共享地址，需先停止旧网关，才能创建按席位管理的网关。升级所有相关 Agent 后再启用新模式。

**可选的仅本席路由**。切换模式前先停止全部网关。选择 **Start seat-only gateway on A**，再用 **Start local gateway on C** 增加第二席。对应接口为 `POST /api/ha/servers/{id}/gateways/{seat}/local`，沿用登录和 CSRF 校验，无请求体。两种模式不能混用。

1. 确认两席都能独立承接流量，再为已有函数设置目标版本。已有网关继续使用各自应用的固定版本。
2. 在上游从转发列表移除 `managed-gateway-a:8080`，确认 C 席仍可访问。停止 A 网关并等待排空和停止确认，再停启 A 应用。共享 DNS 无法代替上游摘流。
3. 复核 A 版本和调用结果，启动 A 本席网关并复核入口，恢复上游转发后再处理 C。若失败，保持该席隔离，选回原摘要并逐席恢复。拆卸数据库前仍要停掉所有网关及应用。此流程需要人工操作，未承诺请求零中断。

**默认全席路由及通用检查**

1. 选择 **Start gateway on C** 等对应按钮并确认。Manager 先复核写代理和所有已运行应用，再保存席位及副本快照。节点按快照生成 Envoy 配置，检查实际 HTTP 响应，不拉取镜像、不发布宿主机端口。
2. 从同项目私网访问 `http://managed-gateway:8080/rest/v1/` 和 `http://managed-gateway:8080/functions/v1/health`。两组路由独立检查健康状态。网关不提供 TLS 终止、API 密钥或 JWT 校验，禁止作为公网入口。
3. 选择对应席位的 **Recheck gateway** 核对应用快照、全部托管副本和两条网关路由。个别副本故障时，Envoy 仍可使用健康副本，管理端的全量复核会失败。复核不会自动重建副本。
4. 有两个或更多运行中的新网关时，选择 **Check all gateways**。若 A 网关停止但 C 仍能通过探测，页面会分别显示 A 未确认和 C 已验证。若公共依赖（如应用副本或写代理）未通过复核、席位发生变化或正在切主，本次整体复核失败。结果只反映检查当时的状态。
5. 仅替换网关时，可保留其他席位的网关，选择目标席位的 **Stop gateway**，确认后重新启动该席。默认模式下，增减应用、更新函数选择或拆卸数据库前，必须停止全部网关。再调整应用并重新启动网关，期间该入口不可用。启动或停止回执未确认时，恢复原节点连接并重试清理。Manager 可继续清理超时启动及未完成的停止操作。即使节点关闭应用开关或证书到期，仍允许停止原网关。

新建的按席网关在停止时关闭入口监听，等待已接收的连接结束，每次最多等待 40 秒。无法确认排空时保留原容器和停止记录，禁止提前变更应用。待连接结束后重试，或等待 Manager 继续清理。排空期间共享 DNS 仍可能返回已停止监听的地址。维护时先复核其他入口，并将新请求移至可用席位。管理端口 9901 仅绑定容器回环。已有旧参数容器沿用原停止方式，逐席重建后才能使用排空功能。这一流程不提供配置热更新。

以 A、C 两席为例，使用 `managed-gateway-a:8080` 和 `managed-gateway-c:8080` 可分别验证入口，默认模式下两个地址都服务全部已托管的应用席。共享名 `managed-gateway:8080` 由 Docker 私网 DNS 解析。停止某个容器后，重新解析的客户端可以访问剩余入口。DNS 本身不检查 HTTP 健康，缓存的地址、已建立的连接和执行中的请求不会自动迁移。请在客户端设置连接超时并检查事务结果，勿盲目重放写请求。

在托管应用测试命令中加上 `HA_GATEWAY_TEST=1`，验证 Manager 重开、应用停机保护、经私网网关读取标记、Edge 健康检查和重复停止。测试所需的镜像和应用开关同上。另加 `HA_DUAL_GATEWAY_TEST=1 HA_FUNCTION_TEST=0 HA_PG_SWITCH_TEST=0` 运行双入口隔离场景。

### 下载托管应用的私网网关配置

在 **Private applications** 中选择 **Download private Envoy config**。Manager 会检查所有规划写代理和所有已托管的应用席位，再核对切换记录和应用身份。至少一个席位正在运行才可下载。若有席位正在启动、停止或复核失败，请刷新后重试。没有启动的席位不会出现在配置里。

下载的 JSON 是 Envoy 静态配置快照。它不会自动创建网关或追踪席位增减。仅用于对应项目的隔离 Docker 私网，不要映射端口到宿主机。更改副本布局后重新下载并替换配置。在已拥有本地镜像的实验机上，将 `config` 设为下载文件的绝对路径，`scope` 设为同一个 Server 清单的 scope，再运行以下前台命令。按 Ctrl+C 结束。

```sh
docker run --rm --pull=never --read-only --cap-drop=ALL \
  --network "${scope:?}" --network-alias private-gateway \
  --mount "type=bind,src=${config:?},dst=/tmp/bootstrap.json,readonly" \
  --entrypoint /usr/local/bin/envoy envoyproxy/envoy:v1.39.6 \
  --concurrency 1 -c /tmp/bootstrap.json
```

从该私网内访问 `http://private-gateway:8080/rest/v1/` 和 `http://private-gateway:8080/functions/v1/health`。两个服务分别轮询健康副本。某服务全部不健康时，该服务返回 503。网关不做 JWT 校验、密钥认证或 TLS 终止。先停止手动启动的网关，再拆卸应用。若已选择函数，该入口也会转发实际函数请求。

### 暂存中断和重试

每次操作使用独立的尝试 ID。文件保存在节点的 `NODE_PROJECT_ROOT/.ha-stage-<节点 ID>/<预留 ID>-<尝试 ID>.json`。文件含该席位的配置、预留和代次，只有承接写入口的席位才包含 Envoy 配置。Agent 不接收外部提供的目标路径、文件内容或命令。提前清理时会留下小型 `.discarded` 标记，阻止迟到写入恢复已撤销的文件。

- 一台不支持暂存时先升级 Agent，再复核。任一写入或回读失败时，即使未收到写入回执，Manager 也会请求三台清理本次尝试。已完整回滚且预留仍有效时可以重新暂存，新尝试使用新 ID。
- 关闭页面或 Manager 重启后，使用 **View reservations → Refresh stages** 查看进度。集群模式 Manager 在启动时及每分钟检查一次，重试待清理记录、回收过期文件，并撤销开始已满 45 秒的未完成写入。不会自动补写或部署。清理期间允许恢复连接后手动 **Retry cleanup**，已确认清理的席位不会再收到重试。
- 清理只针对原节点、原凭据代次和原文件摘要。失联、节点已换代或文件被改动时可能长期显示待清理。先核对目标主机、目录、权限及摘要，保留异常文件排查。已换代时须在原主机独立核查残留，Manager 不会向新代次转发旧清理指令，也不会自动确认完成。紧急吊销凭据仍可执行。过期释放资源预算不代表远端文件已删除。

### 预留范围和接口

Manager 阻止受管项目及待发布配置使用预留端口。其他预留的 CPU、内存和磁盘预算也计入本次准入。外部进程仍可使用宿主机资源，这个操作不会绑定物理端口、设置容器限额、持有域名或锁住源项目。实际部署前仍需现场复核。预留和复核均不启动容器或修改节点文件。

| 管理员接口 | 行为 |
| --- | --- |
| `POST /api/ha/reservations` | 仅接收完整预检方案。客户端报告及额外字段会被拒绝。成功返回 201，端口、容量、资格或源修订冲突返回 409 |
| `GET /api/ha/reservations` | 列出所有有效预留，不包含连接地址、证书或私钥 |
| `POST /api/ha/reservations/{id}/verify` | 请求体为空。200 时仍须检查 `verified`。仅复核通过才返回 `databasePreview`。即使成功，`deploymentAllowed` 仍为 false |
| `POST /api/ha/reservations/{id}/stage` | 空请求体。201 返回暂存记录。409 表示冲突或旧版 Agent，502 表示本次未写入或已回滚，503 时检查是否有待清理记录 |
| `GET /api/ha/stages` | 列出所有未完成清理的尝试，包括已过期项。逐席位展示节点、状态和 SHA-256 |
| `POST /api/ha/stages/{id}/verify` | 使用尝试 ID，空请求体。仅三台都核对成功且预留仍有效时返回 200 和原暂存记录。复核失败时不会重新写入 |
| `POST /api/ha/stages/{id}/allocate` | 空请求体。使用尝试 ID。201 表示已持久分配，200 表示返回该尝试已提交的有效分配。清理结果另查暂存列表 |
| `GET /api/ha/allocations` | 列出当前有效分配和无凭据的配置快照 |
| `POST /api/ha/allocations/{id}/verify` | 空请求体。使用分配 ID。复核通过时返回原记录。清理未完成时返回 503 |
| `POST /api/ha/allocations/{id}/server` | 只接受 `{"slug":"example"}`。首次准备返回 201，同名重试返回 200。发生占用或已退役返回 409，暂存待清理返回 503 |
| `GET /api/ha/servers` | 列出已准备的清单及已退役、待释放的清单 |
| `POST /api/ha/servers/{id}/verify` | 空请求体。成功返回原清单，身份已退役返回 404。项目密钥无法认证时返回 503 |
| `DELETE /api/ha/servers/{id}` | 空请求体。退役及重复退役返回 204，证书或工作目录尚未清理返回 409 |
| `POST /api/ha/servers/{id}/workspace` | 使用 Server ID，空请求体。新准备返回 201，已就绪且复核成功返回 200，Agent 不支持返回 409 |
| `POST /api/ha/servers/{id}/standbys/{seat}` | 仅 B 或 C。空请求体，首次启动 201，重复请求复核成功返回 200 |
| `GET /api/ha/standbys` | 返回 `{standbys:[...]}`，列出未确认停止的备库 |
| `POST /api/ha/standbys/{id}/verify` | 空请求体，实时复核主库和备库，成功返回 200 |
| `DELETE /api/ha/standbys/{id}` | 停止本轮备库并保留原卷，确认后返回 204，503 时检查待清理状态 |
| `GET /api/ha/switches` | 返回 `{switches:[...]}`，仅包含待确认和已切离 A 的记录 |
| `POST /api/ha/primaries/{id}/switch/{seat}` | 空请求体。A、B、C 使用大写。成功返回 200，503 表示仍需确认，使用相同目标重试或指定原主尝试撤销 |
| `POST /api/ha/primaries/{id}/switch/verify` | 空请求体。实时复核已切离 A 的三席角色 |
| `POST /api/ha/primaries/{id}/writer` | 空请求体。实时核对后返回 primaryId、serverId、systemId、seat、host 和 port，切换待确认时返回 409 |
| `POST /api/ha/primaries/{id}/writer-routes` | 空请求体，确认所有规划入口后返回当前主库、按席位排列的 hosts 和 ids、端口及 checkedAt。核对不完整时返回 409 |
| `POST /api/ha/primaries/{id}/app-gateway` | 空请求体，返回 `primaryId`、按席位排列的 `appIds` 和 Envoy `config`。无法确认时返回 409 |
| `POST /api/ha/servers/{id}/functions/token` | 仅接受管理员 password，返回 token 和 expiresAt，项目级 anon 权限，有效期五分钟 |
| `DELETE /api/ha/servers/{id}/functions/{name}/{sha256}` | 空请求体，删除未选中的 Manager 版本记录，成功或已不存在返回 204，选中时返回 409 |
| `GET /api/ha/trust-rotations` | 当前候选证书和三席回执 |
| `POST /api/ha/trust-rotations/{currentId}` | 空请求体，准备或继续候选安装 |
| `POST /api/ha/trust-rotations/{currentId}/verify` | 空请求体，复核候选与公开 CA 摘要 |
| `DELETE /api/ha/trust-rotations/{currentId}/{nextId}` | 只移除该配对的候选 |
| `GET /api/ha/servers/{id}/functions/seats` | 按应用 ID 返回运行时固定的函数名称和摘要 |
| `POST /api/ha/servers/{id}/functions/rollout` | name、expected 和 sha256 指定已有函数的旧目标和新目标，成功返回 204 |
| `GET /api/ha/servers/{id}/functions` | 返回 `{versions:[...]}`，active 表示下次启动选中 |
| `POST /api/ha/servers/{id}/functions` | JSON 字段 name，另选 source 字符串或 files 文件名到源码的映射，成功返回 204 |
| `POST /api/ha/servers/{id}/functions/select` | JSON 字段 name、sha256 和 expected，expected 为原选择摘要，未选择时传空串。sha256 为空串时停用。成功返回 204，状态冲突返回 409 |
| `POST /api/ha/primaries/{id}/gateway-routes` | 空请求体，批量复核至少两个运行中的按席网关。返回 primaryId、checkedAt、routes，各项包含 id、seat、verified。单个入口未通过时仍返回各席结果，公共依赖或快照异常时返回 409 |
| `GET /api/ha/gateways` | 返回 `{gateways:[...]}`，包括运行中和待清理的记录 |
| `POST /api/ha/servers/{id}/gateways/{seat}` | 空请求体，在选中应用席启动，已存在时复核同席网关 |
| `POST /api/ha/gateways/{id}/verify` | 空请求体，复核快照、托管副本和私网路由 |
| `DELETE /api/ha/gateways/{id}` | 停止原网关，确认后返回 204 |
| `GET /api/ha/apps` | 返回 `{apps:[...]}`，列出托管应用记录 |
| `GET /api/ha/servers/{id}/app-logs` | 读取各席位的应用日志计数，缺少 counts 表示该席位不可用 |
| `POST /api/ha/servers/{id}/app-batches/{seats}` | 空请求体，席位组合为 AB、AC、BC 或 ABC，成功返回 apps 数组，失败后刷新列表 |
| `POST /api/ha/servers/{id}/apps/{seat}` | 空请求体，按计划启动该席副本，已有记录时复核 |
| `POST /api/ha/apps/{id}/verify` | 空请求体，按副本检查身份和 HTTP 响应 |
| `DELETE /api/ha/apps/{id}` | 停止该席应用，确认后返回 204 |
| `GET /api/ha/writers` | 返回 `{writers:[...]}`，列出仍需管理的私网写代理 |
| `POST /api/ha/servers/{id}/writers/{seat}` | 仅允许规划了写入口的席位，空请求体。首次 201，重复启动复核后 200 |
| `POST /api/ha/writers/{id}/verify` | 空请求体，复核当前主库、代理健康状态与实际 SQL 连接 |
| `DELETE /api/ha/writers/{id}` | 停止并移除对应代理，已确认后返回 204 |
| `POST /api/ha/servers/{id}/primary` | 空请求体，首次启动 201，重复请求复核原操作成功返回 200 |
| `GET /api/ha/primaries` | 返回 `{primaries:[...]}`，仅列出尚未确认停止的运行记录 |
| `POST /api/ha/primaries/{id}/verify` | 空请求体，实时复核运行记录和主库身份，成功返回 200 |
| `DELETE /api/ha/primaries/{id}` | 正常停机并保留原卷，确认后返回 204，503 时检查待清理状态 |
| `POST /api/ha/servers/{id}/seed` | 空请求体，首次确认返回 201，已初始化且复核成功返回 200。未收到回执时保留原卷 |
| `GET /api/ha/seeds` | 返回 `{seeds:[...]}`，数据库系统标识 `systemId` 按字符串处理 |
| `POST /api/ha/servers/{id}/seed/verify` | 空请求体，只读复核成功返回 200，身份或存储无法确认时返回 409 |
| `POST /api/ha/servers/{id}/dcs` | 空请求体，新启动返回 201，运行期间重复请求经复核返回 200。缺少工作目录、可用证书或执行能力返回 409 |
| `GET /api/ha/dcs` | 列出未完成停止的运行记录及三席最近进度 |
| `POST /api/ha/dcs/{id}/verify` | 使用运行 ID，空请求体。容器与三端复核通过返回 200 |
| `DELETE /api/ha/dcs/{id}` | 使用运行 ID，空请求体。全部停止或重复停止返回 204，部分停止保留进度并返回 503，不删除数据 |
| `GET /api/ha/workspaces` | 返回未清理的操作、各席位进度和配置摘要 |
| `POST /api/ha/workspaces/{id}/verify` | 使用工作目录操作 ID，空请求体。三台复核通过返回 200 |
| `DELETE /api/ha/workspaces/{id}` | 使用工作目录操作 ID，空请求体。完成或重复清理返回 204。已就绪但无法确认三席仍为空时返回 409，已开始但未清完返回 503 |
| `POST /api/ha/servers/{id}/trust` | 空请求体。首次安装返回 201，已安装时复核通过返回 200。409 表示冲突、复核失败或旧版 Agent。502 表示未下发或已回滚，503 时查看待清理记录 |
| `GET /api/ha/trust` | 返回未清理的操作、各席位摘要、进度和有效期，不包含证书或密钥 |
| `POST /api/ha/trust/{id}/verify` | 使用证书操作 ID，空请求体。三台回读通过返回 200 |
| `DELETE /api/ha/trust/{id}` | 使用证书操作 ID，空请求体。三台确认移除或重复清理返回 204。部分完成保留进度 |
| `DELETE /api/ha/allocations/{id}` | 空请求体。清理未完成或仍有已准备的身份时返回 409。成功或重复释放返回 204 |
| `DELETE /api/ha/stages/{id}` | 使用尝试 ID，空请求体。全部清理后返回 204，已清理可重复调用。未完成时保留进度 |
| `DELETE /api/ha/reservations/{id}` | 空请求体。成功返回 204，存在活动暂存时返回 409，预留过期或已释放时返回 404 |

所有写请求都沿用管理登录、Origin 和 CSRF 校验。若提交后连接丢失，先刷新预留列表确认结果。

本机的[三节点引导演练](ha-lab.md#从三台临时-agent-的暂存文件引导)使用单独生成的实验数据。它不会读取此页面的实际记录，也不接受管理员上传的配置文件。

## 如何判读

| 信号 | Manager 会检查的内容 | 仍需另行核实 |
| --- | --- | --- |
| 身份、故障域和版本 | 仅接受已注册、活动且心跳新鲜的远端节点，排除重复 ID、相同 Agent IP 和缺少运行权限的节点。核对请求前后的身份代次、能力集和当前 Agent 可执行文件 SHA-256 | 故障域来自注册信息。不同 IP 无法证明电源、网络或磁盘互相独立。二进制一致也无法证明完整镜像、模板、配置与密钥一致 |
| 资源与端口 | 通过现有 mTLS 按节点取 CPU、内存、数据盘快照和监听状态，同时查 Manager 生效及待应用的端口预留。资源样本须小于 45 秒，最多允许时钟快 5 秒 | 快照无法证明高峰吞吐。还需核对磁盘 IOPS、WAL 增速、网络延迟、其他项目抢占与可持续余量 |
| 入口和写路径 | 检查域名格式、逐节点端口冲突、角色冗余和五类写路径 | 预检不会向输入的域名发请求。需实际验证 DNS、负载均衡、证书、就绪探针、主库角色检查、旧主隔离与连接重建 |
| 恢复依据 | 核对最近 50 个任务内的成功本机恢复点、项目身份、修订、数据库与资产清单。报告展示 PostgreSQL 版本、镜像 ID 和模板摘要 | 未重新读取备份文件。数据库备份、WAL 和本机恢复点范围不同。需要异机隔离恢复、验证独立凭据、密钥、对象版本、TLS 和入口配置 |

能力集 v1 只提供资源与端口探测，v2 增加项目运行权限，v3 增加托管 TLS。版本号表示能力组合。已选节点的实际程序摘要由独立的 mTLS `GET /internal/v1/node/build` 提供。旧 Agent 的心跳保持兼容。缺少摘要、能力集变化或摘要不同都会阻断预检。跨 CPU 架构可能生成不同程序摘要，当前预览只按相同二进制保守核对。

## 各席位容量明细

报告的可选字段 `capacityBySeat` 将各服务的常驻副本、数据库后端连接和连接池客户端按 A、B、C 拆分。池容量只计可用节点。全局直连、运维、重连和发布重叠等预算仍看汇总，不能把每席的常驻值当作集群上限。资源余量是采样空闲值减去配置下限，负数表示缺口，采样过期时隐藏余量。CPU 使用千分之一核，内存用 MiB，磁盘用 GiB。这里展示规划结果，不对容器施加资源限制。

## 连接预算与故障余量

- **数据库连接**按单一写主核算。每个直连服务以单副本连接池上限乘以所有计划副本数。Supavisor 的单实例上限包含所有角色与数据库的后端池总和，另加内部池。再计入单活 Realtime、其他直连服务和可选的直接 SQL 客户端。
- **发布重叠**按全部服务同时出现 **Extra** 个额外副本核算。即使某一节点当前不可用，也不会把计划连接开销从预算中删去。保留至少 10 个运维连接和独立的正数重连余量。扣除所有开销后，PostgreSQL 剩余连接必须大于零。
- **池化连接**只计入 Supavisor 客户端。外部池化客户端加上经池化服务的所有常驻和发布重叠连接，共同占用客户端槽位。Supavisor 后端连接已经单独计入数据库，前端客户端不会再计一次。填写前需确认实际服务支持选择的连接模式。
- **故障余量**按每个服务分别核算。先移除一个副本，再独立模拟移除某故障域的所有成员。两种情形均不计发布临时副本带来的容量。报告展示剩余服务副本数减最低需求，以及剩余 Supavisor 客户端容量减高峰需求。负数表示缺口。剩余成员还应满足至少两票的仲裁和三类入口可用。

例如三个节点均通过检查，示例配置下直连服务及 Supavisor 常驻后端占用 `3 × (10 + 8 + 6 + 20 + 5) = 147`。加上 5 个 Realtime 和 10 个其他直连，稳定占用为 162。发布额外 49、重连 15、运维 10，数据库上限 250 时剩余 **14**。Functions 通过 Supavisor，需 `(3 + 1) × 8 = 32` 个池化客户端槽位。另有 100 个外部池化客户端。失去一个节点后剩余两台 Supavisor，每台 100 个客户端槽位，余量为 **68**。

将 PostgREST 副本分布改成 `3 / 1 / 0`，最低需求设为 2。仅损失一个副本后仍有 3 个可用，但损失 A 所在故障域后只剩 1 个。报告会指出该域少 1 个副本。此类计算只用于筛查部署方案，不能代替吞吐、P95/P99、错误率、连接等待和重试风暴的实测。

## REST 读写分离与过载保护

单机流程不变。HA 默认读写都走主库。需要分摊允许短暂滞后的列表、报表等查询时，在各应用节点安装或更新 Agent 时同时指定 `--runtime --ha-apps on --ha-read-replicas on`（保留原有安装参数）。每个应用席位增加一个连接本机 PostgreSQL 的只读 PostgREST，使用 TLS 校验主机名。**在原预检预算之外，每台数据库再预留一个 REST 连接池的上限**，包括可能升主的节点。

新集群初始化会安装读取检查函数。已有集群先用 `supabase_admin` 在可写的 `postgres` 库执行 [read_guard.sql](../../internal/hapgseed/read_guard.sql)，等待复制追平，再逐席位更新 Agent、启动应用并滚动重建 Envoy。旧网关在重建前仍使用旧配置。只读实例禁用了数据库通知，表结构变化后需逐席位刷新只读 PostgREST 的 schema 缓存。回滚时先停止发送请求头，再按席位停止旧网关和应用、设置 `--ha-read-replicas off` 并重启应用和网关。

仅单表或视图的 GET、HEAD 支持显式选择最终一致性，例如已有鉴权请求可增加以下请求头。

```http
GET /rest/v1/orders?select=id,status&limit=20 HTTP/1.1
X-SBI-Read-Consistency: eventual
```

写后立即查询、权限变更后查询应省略该头。RPC、写操作、带方法覆盖头的请求和默认读取均走主库。只读请求在事务内检查备库角色、复制连接、回放状态和最近一次收发时间。收发超过 5 秒、已知 WAL 差距超过 256 KiB、存在积压且最近 5 秒没有事务回放时均拒绝读备。空闲无心跳时也会回退。此策略不能保证数据最多滞后 5 秒。

网关优先选健康备库，全部不可用时回主库。符合条件的读取遇到连接失败或 503 最多重试一次，恢复健康后自动回切。写请求不自动重试。每个 Envoy 的常规 REST 和只读 REST 各自限制并发，常规组每个配置端点允许 12 个活动请求和 4 个排队请求，上限为 36 和 12。只读组采用最少在途请求策略，具体额度见下表。读备回退主库时仍使用只读组额度。超限返回 503，请求结束后自动释放额度。多个网关的额度会叠加，预算应覆盖全部读取回主库的情况。PostgREST 进程意外退出由 Docker 自动重启，手动停止保持生效。新建的 HA PostgREST 使用 `GHCRTS=-N2 -A4m -qg`，每个进程使用两个运行时调度单元并关闭并行垃圾回收。升级需逐席位摘流并重建 PostgREST 与 Envoy，单纯重启已有容器不会修改配置。

### 延迟反馈和连接池

显式读备流量使用 Envoy 自适应并发过滤器。它每 500 毫秒按 P90 响应时间调整入口额度，约每 30 秒重新采样基准延迟，带 20% 抖动。入口额度包含等待中的请求，网关根据本席连接池上限和快照中的运行席位选择额度。常规读取、写入、RPC 和其他服务不计入这个延迟样本。网关拒绝的请求返回 503。

| 读备网关条件 | 每网关自适应额度 | 只读活动上限 | 只读排队上限 |
|---|---:|---:|---:|
| 三席运行、逐席部署网关、本席业务池上限至少 8 | 129–168 | 120 | 72 |
| 其他情况，n 为运行席位数 | 22n–28n | 20n | 8n |

上游连接按主机分别复用，特定主机可能先出现排队。三席配置为这种偏斜留出排队空间，自适应额度仍限制总在途请求。已有网关需滚动重建才能启用。主库回退、慢查询或连接池较小时，更多在途请求可能增加尾延迟。部署前应按各节点实际资源复测，尤其要观察备库不可用时的写入延迟。仅改网关参数不增加 PostgreSQL 连接数。

PostgREST 按需建立业务连接。Agent 在创建容器时依据预检分配的单实例池上限设置等待和空闲时间，单条连接最大生命周期设为 1,800 秒。

| 业务池上限 | 获取连接等待上限 | 空闲过期参数 |
|---|---:|---:|
| 1 至 7 | 4 秒 | 30 秒 |
| 8 至 15 | 2 秒 | 15 秒 |
| 16 及以上 | 1 秒 | 10 秒 |

请求等待连接超时会得到 504 和 `PGRST003`，不影响已经运行的事务。空闲连接可在下次借用时更新，不能据此减少预检预算。写实例还要为数据库通知额外保留一条 LISTEN 连接。池上限不会随流量自行改变，调节上限和超时需重新预检并滚动重建。

按[查询诊断手册](../../scripts/ha-query-health.md)采样主备节点，核对活跃查询、索引使用、缓存块访问和执行计划。商品表聚簇脚本只适用于刚初始化的实验库。它需要排他锁，未接入租户安装或升级流程。

## 重连预算

**Reconnect budget** 只显示估算。它不会修改预留、计划摘要或准入结果，也不执行重连。旧报告缺少可选的 `reconnectPlan` 或 `poolReconnect` 时，不推算缺失数据。

- PostgreSQL 按发布峰值的后端连接全部重建估算。上例为 `162 + 49 = 211`。每批只用 15 个重连预留，至少需 15 批。运维预留不足 10、未预留重连或最终余量不为正时，不提供可用批次。
- Supavisor 按每个故障域失效后的客户端容量单独估算。上例剩余 200 个槽位，需容纳 132 个新客户端，最多允许 68 个旧客户端同时在线。若所有旧连接仍在，分批替换可先开 68 个，释放对应旧连接后再开 64 个。没有仲裁、SQL 入口或写入口时，先恢复这些前提。存活容量低于峰值时，即使全部排空也有缺口。
- **Old clients still connected** 默认 100%，客户端数量向上取整。**Drain first** 表示一次同时接入全部新客户端之前要释放的旧连接数，示例中为 `132 − 68 = 64`。滑到 50% 时只剩 66 个旧连接，无需先排空。滑块只改变浏览器内的建议，不改变分批估算或发送请求。

实际连接建立速度、故障期间的队列、旧连接存活时间和错误率仍需按[实机验收](ha-host-acceptance.md)测量。

## API 和回归

管理员会话的 `GET /api/session` 仅在集群模式返回 `haPreflight: true`。集群的两个接口都要求管理员会话，响应为 `Cache-Control: no-store`。

- `GET /api/ha/preflight` 返回脱敏节点、本机项目、允许的端口范围和完整 `example`。读取清单不会连接远端。
- `POST /api/ha/preflight` 发送编辑后的完整 `example` 对象。保留 `mode: "ha"`、三个席位、六组服务和所有显式零值。未选席位使用空 ID 与代次 0。使用同源 Origin、会话和 CSRF 请求头。只接受 JSON，最大 32 KiB，不接受 URL 参数、重复字段、额外字段或省略值。
- HTTP 200 代表检查完成。查看 `issues` 和 `releaseBlockers`，`deploymentAllowed` 固定为 `false`。HTTP 400 表示请求格式错误，422 表示方案值非法，429 表示两个预检并发名额已占用，503 表示无法可靠获取清单。每次最多联系三个已选节点，单节点探测最多 7 秒，单次检查上下文上限 10 秒。

本地回归使用临时数据库、模拟故障和回环 mTLS。无需真实 Docker 或实际集群。

```sh
make test-node-routing
go test -race ./internal/haconfig ./apps/manager/internal/store ./apps/manager/internal/hapreflight ./apps/manager/internal/nodes ./apps/manager/internal/httpapi ./internal/contracts ./internal/nodeidentity
npm run test --workspace apps/web -- --run src/features/ha/PreflightPage.test.tsx src/features/projects/ProjectsPage.test.tsx src/app/router.test.tsx src/app/AppShell.test.tsx
npm run lint --workspace apps/web
```

即使所有规划问题都消除，仍须完成[路线图](../superpowers/plans/2026-12-12-supabase-deployment-modes-ha-dr-roadmap.md)中的独立故障域验收、异机恢复、Manager 离线时的选主与隔离、滚动发布高峰和业务级故障演练。预览不发布可承诺的 RPO、RTO 或吞吐上限。

### 实验性 Agent 写入口

新装默认关闭。实验节点可在 runtime 模式的 join 或 start 使用 `--ha-writer-ingress on`，须先配置 etcd 和 standby 所需镜像，A 席另需 seed、primary 镜像。已有节点省略参数沿用保存的设置，显式关闭用 `--ha-writer-ingress off`。只读模式不启用。

宿主机预置节点状态目录同级的 `STATE_DIR-writer`，默认 `/var/lib/supabase-manager-node-writer`。预检只读挂载，服务进程可写挂载为 `/node-writer`，身份目录 `/node` 始终只读。脚本设置 `NODE_HA_WRITER_INGRESS=1` 和 `NODE_HA_WRITER_DIR=/node-writer`。手工运行未设置独立目录时回退至 `NODE_STATE_DIR`。旧环境迁移前先停旧进程，完整保留授权文件、`.writer-ingress/` 和 `.writer-ingress.initialized`，禁止用空历史替代。

由本机管理员在写入口目录预置权限为 0600 的 `writer-ingress.json`，包含 `switch`（就绪请求）、`previous`（已确认的本席任期，含 Scope、SystemID、Seat、Cluster、Revision、Lease、Timeline）、`listen`（私网 IP）、`database`（本席数据库容器 IP）和 `limit`（连接上限）。监听计划 WriterPort，后端端口 5432。先确认没有其他代理占用该端口。

每个 Agent 只支持一个已确认任期。运行时复核授权文件、仲裁、证书、工作区及容器网络。证明失效时拒绝新连接并断开已有会话。

**不重启 Agent 交接任期**。先由可信本地流程确认旧主隔离和提升前的复制进度。将完整的新授权文件写在同目录，设置 0600，再原子替换原文件。不要原地编辑。Agent 每秒检查文件，内容变化或读取失败时先关闭旧监听并等待会话结束。恢复原文件或重启进程不能重新开放已持久撤销的入口。

- `switch.id` 使用新操作 ID，`switch.epoch` 递增，`previous` 填本席新确认任期。保持 DCS、主运行实例、备库、种子、监听地址、容器 IP 和连接上限不变。
- 新增 `handoff`。其中 `Previous` 为上一个写主任期，`Current` 等于顶层 `previous`。另提供 `OldWriterIsolated`、`Synchronous`、`ReplayTimeline`、`FlushLSN` 和 `ReplayLSN`。必须使用真实观测数据。仅失去租约不能证明旧主已隔离。
- 新监听仍需实时归属检查通过才能转发。此机制不执行隔离或提升。重启前须复核磁盘上的授权。

**持久状态**。仅在 Agent 独占、可写且持久的写入口目录 中启用。目录必须归当前用户所有，权限 0700。首次启用会创建 `.writer-ingress.initialized` 和 `.writer-ingress/`，后者以 0600 文件保存完整授权和校验和。禁止将其写入日志或共享诊断包。正常重启可使用完全相同且有效的授权。已撤销的授权须按上述交接流程更新。并发实例、记录损坏或已初始化目录丢失时拒绝启动。不要手工清除记录。整盘回滚或同时篡改授权和状态仍可能造成回放。

### 通过写入许可切流

默认代理保留原来的 Patroni 健康检查。启用受控切流前，三席均须分配 WriterPort 并配置本机写入口，主库使用本地授权，备库使用签名授权。每席的 Envoy 所在项目内网必须能到达三个门控监听地址。Docker 的 internal 网络不会自动提供到宿主机私网的路由，须事先验证网络和访问控制。禁止对公网开放端口。先移流并停止依赖应用和旧代理，保留原路由配置直到旧代理清理完成。

在已登记写入口、数据库镜像和 Envoy 镜像的各运行时节点执行以下命令，替换为实际地址，顺序固定为 A、B、C。

```bash
sudo ./scripts/install-supabase-node.sh start --runtime \
  --ha-writer-gates 10.42.0.11:8003,10.42.0.12:8003,10.42.0.13:8003
```

本机地址须与 writer-ingress.json 的 listen 一致。三个 IPv4 地址必须是各不相同的私网地址，端口匹配对应席位且不能为 5432。安装预检拒绝不支持此功能的旧镜像。重启时省略参数会沿用已有容器的配置。切换地址或使用 `--ha-writer-gates off` 前，先按原配置停止全部相关代理，随后再按新配置启动。

应用仍使用原 writer 别名和 5432 端口，并保持 PostgreSQL TLS 主机名校验。Envoy 只向已登记的受控端口发送 PostgreSQL SSLRequest，收到 S 后才认为可达。实际授权由本机 WriterGate 核验，授权撤销后断开旧连接。没有可用端口时不会直连数据库。健康检查只验证端口可用性，单写安全仍依赖各席的仲裁、租约和隔离证明。该模式只负责 SQL 流量，HTTP 和对象存储需单独控制。

### 单任期签名接管

该实验选项默认关闭。候选 Agent 在独立写入口目录中预置 `writer-ingress.json`，保留本席地址与限额。`previous` 填写经过独立确认的旧主任期，`switch` 为本席的 ready 请求，`leader` 和 `target` 均指向本席。省略 `handoff`，把独立签发方 Ed25519 公钥的标准 Base64 编码填入 `grantKey`。签发密钥与旧主隔离密钥分开保管。

- 同机投递使用 `WriterGrantDirectory` 原子替换 `writer-grant.json`。该文件由控制器生成，禁止手工填写或复制历史授权。
- 远程投递另设 `grantPort` 和 `grantClientSHA256`。端口绑定本席私网 IPv4，须大于等于 1024，避开 5432、写入口和已占用端口。指纹为专用客户端叶证书 DER 的 SHA-256 小写十六进制。目录中另放专用 `grant-server.crt`、`grant-server.key`、`grant-client-ca.crt`，均为本用户所有的 0600 文件。只允许授权控制器访问此端口。接收端不会从请求中读取目录、数据库地址或新的信任根。
- 控制器通过 `NewRemoteWriterIssuer` 固定两个候选地址及不同的服务端证书指纹，按获选席位单播。签发前复查旧主隔离和当前任期。签名绑定部署清单、配置代次、同步策略和交接证据，最长有效 10 秒，要求各节点时钟同步。丢失续签后，已有许可最迟在到期时撤销，断开已有连接。
- Agent 首次收到有效签名时记录唯一后继。后续授权必须对应相同交接证据。重启不会清空这一约束。写入口还需要本机实时检查通过。下一次换主须重新安排可信授权，禁止清空历史以强行接管。

节点安装器的 `--ha-writer-grant-dir PATH` 选项接收专用 0700 目录。放入基础 `writer-ingress.json`、`grant-key.pub`、`grant-port`、`grant-client.crt`、`grant-client-ca.crt`、`grant-server.crt` 和 `grant-server.key`，各文件 0600。基础配置不包含 `handoff`、`grantKey`、`grantPort` 或 `grantClientSHA256`。安装器用 Python 3 和 OpenSSL 导入标准 Base64 公钥、端口及客户端证书指纹，并将服务端证书、私钥及客户端 CA 只读挂载。首次安装使用全新目录，重启保持配置一致，换任期按下文更新并保留授权日志。禁止把签发私钥交给接收端。

### 分布式接管实验

在现任主库健康且租约有效时，为另外两席分别准备采样配置和签名写入口。控制器须部署在主库之外，可与其中一席的采样服务共用 Agent。先按[独立见证手册](ha-witness.md)配置管理主机。新安装默认关闭。已注册的备库可用以下命令启动，先将两个镜像变量设为本机完整的 sha256 镜像 ID。

```bash
sudo ./scripts/install-supabase-node.sh start --runtime \
  --ha-etcd-image "$ETCD_IMAGE_ID" --ha-standby-image "$PATRONI_IMAGE_ID" \
  --ha-writer-grant-dir /etc/supabase/standby-grant \
  --ha-takeover-dir /etc/supabase/takeover
```

首次加入可在 `join --runtime` 时传入同样的选项。独立控制器只需在运行时节点上增加 `--ha-takeover-dir`。已有容器时省略该选项会继承目录，显式传 `off` 关闭接管服务。执行 `stop` 删除容器后需重新提供选项。签名写入口按[单任期签名接管](#单任期签名接管)单独配置。

接管目录独占，权限 0700，文件均为 0600，由 Agent 运行用户持有。安装器只读挂载，替换旧容器前要求新镜像通过离线检查并返回 `ha-takeover-v1-ready`。安装器不签发信任材料。预置 `takeover.json` 和下列对应文件，不放入无关文件。

- 公共字段包括 `role`、当前 Agent 的 `nodeId` 和 `generation`、前任 `previous`（字段为 `Scope,SystemID,Seat,Cluster,Revision,Lease,Timeline`）、信任和证书有效期内的 RFC3339 时间 `expiresAt`、见证 Ed25519 公钥 `witness`（标准 Base64）及见证端点 `fence`。端点包含 `address`（私网 IP 和端口）、`serverName`、`peerSHA256`（叶证书 DER 的小写十六进制摘要）。`dcsMember` 指定成员名，`dcsHosts` 将 `dcs-a`、`dcs-b`、`dcs-c` 映射至三个不同的私网 IPv4。须预先打通 etcd TLS 2379 和各服务私网端口。
- `role=replica` 需要 `replica` 对象，包含 `request`、监听地址 `address`、控制器采样客户端证书指纹 `controllerSHA256`。监听端口与写入口、授权和 Agent 端口分开。
- `role=controller` 需要 `standbys` 数组，两个备库各一项，含 `request`、采样端点 `sample` 和授权端点 `writer`。同机运行采样时也填写 `replica`。两端对应席位的请求须一致，使用 `inspect`，leader 和 target 均为 previous.Seat，两席均须有有效 WriterPort。
- 所有节点为 `dcs` 和 `fence` 各提供一组 `<名称>-client.crt`、`<名称>-client.key`、`<名称>-server-ca.crt`。控制器为 `sample` 和 `grant` 另备同格式的两组文件，以及 `grant-signer.key`（标准 Base64 编码的 32 字节 Ed25519 种子，与见证密钥分离）。本地采样另需 `sample-server.crt`、`sample-server.key`、`sample-client-ca.crt`。

Agent 开始监听后仍需等待两席日志出现 `HA replica sampler pinned`，控制器出现 `HA controller armed for pinned lease`。依赖未就绪时会重试，原租约仍有效时定期重新绑定。配置改变或过期会停止接管服务。提升结果不明时先核对实际主库和租约，禁止盲目重试。每份配置只覆盖指定任期，切换任期后须重新登记。

出现 `HA controller withheld authorization` 时按日志中的 `reason` 排查。原因变化立即记录，相同原因连续出现时每分钟记录一次。

| 原因 | 优先核对 |
| --- | --- |
| `replica_pin`、`replica_sample`、`replica_identity` | 两席采样服务、证书、卷和进程身份 |
| `dcs_unverified`、`sync_unverified` | etcd 多数、主租约、同步席记录 |
| `no_candidate`、`candidate_changed`、`replay_lag`、`replay_regressed`、`replay_ahead` | 候选身份、时间线、回放位置与允许的落后量 |
| `isolation_unverified`、`ownership` | 独立见证、旧主隔离锁、本地登记及工作区占用 |
| `reservation_changed` | 预留前状态已变化，等待控制器重新确认 |
| `reservation_uncertain`、`promotion_uncertain`、`leader_unverified`、`reconcile_required` | 先核对预留记录、实际写主和时间线，禁止手动重发提升或删除预留 |
| `writer_grant` | 当前租约、签名授权投递和接收端，保持写入口关闭直到核验成功 |


在线旧主由 `RemoteFencePeer.Serve` 排空并停机。计划使用断电隔离时，须预先把见证指向独立管理面，使用 `NewPowerWitness` 和 `PowerWitness.Serve`。同一任期共享同一见证对象。设备适配须能查询不可变主机及卷标识、持续断电锁、禁止自动重启、卷隔离，以及该锁下独立读取的最终 WAL。锁或 WAL 改变后停止签名。没有这些能力时保持停写，禁止用网络失联、最后一次监控读数或备库回放位置代替。

### 跨任期重新登记

以 A→B 后准备 B→C 为例。恢复期间安排停写窗口。旧见证一旦失去隔离锁，或原控制器、见证、采样服务停止，B 的短期授权就不能继续续签。禁止为了恢复写入跳过核验。

1. 独立核对 B 的实际租约、时间线、数据库身份和最新 WAL。新版 Agent 首次接受授权时会把完整签名对象保存在 B 的 `STATE_DIR-writer/.writer-ingress/grant-<源任期Revision>.json`。将这份只读历史记录用于下一轮登记。老版本须提前从实时授权文件中留存对应签名对象。对照本机日志确认其 Proof 匹配获选结果。不要把历史对象写回实时授权文件。签名历史、任期和租约数字必须保持整数精度。
2. 在受控恢复流程中确保旧主不能以写模式启动，恢复三席仲裁和两个健康的流复制备库。原 A 必须使用原有托管容器与卷、原 seed 和 primary 镜像标识及锁定的备库身份，保留 `--ha-seed-image`、`--ha-primary-image` 和匹配的 `--ha-standby-image`，请求中省略 standbyId。若使用新卷替代 A，须先完成[替代席候选资格检查](#替代席候选资格检查)，不能直接参选。
3. 在运行中的 B 上执行 `sudo ./scripts/install-supabase-node.sh start --runtime --ha-confirm-writer recovered`。这一步由运维人员发起。Agent 核对本机接受的交接证明和签名、三席 etcd 状态、数据库与容器身份、当前主库的精确租约和时间线。两个不同的备库都要处于禁止自行提升的状态，使用 TLS 流复制并回放到本次检查的刷盘位置，严格同步模式还要求同步备库。检查通过后自动生成新的本机授权并走离线预检，失败时保留原服务。命令会重启 Agent，使用非默认状态目录时补上原 `--state-dir`。

   若旧版本缺少签名存档，独立核实上述条件后可在 B 准备 0600 的本机写入口配置，保留原地址、限额和本席 ready 请求，换用新 switch.id 和更大的 epoch。把 `previous` 设为已核实的 B 任期，`handoff` 填入已接受的完整 Proof，移除 grant 相关字段。执行 `sudo ./scripts/install-supabase-node.sh start --runtime --ha-confirm-writer /root/b-confirmed.json`。安装器预检后停止本席接管服务和授权接收，保留历史并改为核验本机租约。只有与本席持久记录完全相符的交接才能通过。确认三席和 B 的实时写入检查成功后再切换见证。
4. 为 B 的主机和卷更新[设备与管理服务登记](ha-management.md)，再重新部署独立见证。为 A、C 准备新任期配置，控制器也移出 B。两席 inspect 请求均指向 B。写入口 ready 请求仍指向各自本席。全新写入口按首次安装办理。已有日志的写入口在基础 JSON 中更新 switch.id、epoch、previous，并在 `grantHistory` 数组中按顺序放入从本机登记任期到 B 的完整签名对象。沿用原签发密钥、端点和部署身份。若中间跨过多任，必须连续提供每次交接，不能跳过或拼接分支。
5. 使用前述 `--ha-writer-grant-dir` 和 `--ha-takeover-dir` 重新启动两席。预检失败时原配置继续保留。历史签名只证明任期衔接，不能开启写入口。确认两席采样与控制器就绪后，下一次故障才可进入接管流程。缺少原始证明、旧主隔离状态不明或租约发生意外变化时停止操作，保留日志供核对。


### 为未当选备库生成下一任期登记

例如 A→B 后，在仍为备库的 C 上执行。仅适用于运行中的新版 Agent 已配置独立采样服务（`role=replica`）和签名写入口，且控制器客户端身份、见证公钥、地址与证书不变的情况。先从 B 安全取得上述 `grant-<源任期Revision>.json`，将单份签名档案保存为本机 root 所有、权限 0600 的普通文件。不能使用只有 Proof 的文件。

```sh
sudo ./scripts/install-supabase-node.sh prepare-next-term \
  --ha-handoff /root/a-to-b.json \
  --ha-output-dir /root/c-next
```

使用非默认状态目录时追加原 `--state-dir`。输出目录须为未使用的新路径，位于现有运行目录之外。省略输出目录时命令向标准输出写入含 `writer` 和 `takeover` 的 JSON。请勿把输出发送到公共日志或用会舍入大整数的工具转写。

Agent 使用原登记公钥验证签名，并核对本席历史、来源任期、部署及同步策略。普通备库附上本次交接，替代席保留从新卷加入起的完整签名链。两份配置共享新操作 ID 和 epoch。旧签名即使已过实时授权期也只能证明历史连续性。命令不延长登记期限、不发布配置、不停止服务。

核对 B 的实时租约、独立见证和控制器新登记后，在两个独立的私有目录中分别准备原授权材料和原采样材料。用生成的 `writer-ingress.json` 和 `takeover.json` 分别替换这两份副本里的同名文件。授权端口、签发公钥和客户端指纹由原授权材料重新提供。按上一节用 `start --runtime --ha-writer-grant-dir ... --ha-takeover-dir ...` 安装并确认两席采样和控制器已就绪。不要直接覆盖运行目录。

若本席当选，按上一节执行 `--ha-confirm-writer recovered`。若本席兼任控制器、需更换信任材料或跨过尚未登记的多次交接，则使用完整的跨任期重新登记流程。

### 为独立控制器生成下一任期登记

以 A→B 为例。使用与 C 和[独立见证](ha-witness.md#为下一任期生成见证登记)相同的 B 签名交接档案。原控制器须仍运行、登记未过期，并且没有兼任采样。生成配置期间旧服务继续运行。

准备 root 所有、权限 0600 的 `/root/standbys.json`，内容为两项组成的 JSON 数组，顺序任意。

- C 项只需 `request`。直接使用 C 新生成的 `takeover.json` 中的 `replica.request`。控制器从本机原登记继承 C 的 `sample` 和 `writer`。若自行填写两者，必须和原登记完全一致。
- 新卷 A 项包含 `request`、`sample` 和 `writer`。使用已确认资格的 A 的下一任期采样请求。两个端点分别填写 `address`、`serverName` 和独立核验的 `peerSHA256`，不得复用 B 的端点或证书。
- 两份请求使用 `action=inspect`，`leader` 和 `target` 均为 B，各自的 ID 必须更新，epoch 须大于两份原登记的值。保留整数精度。不得把私钥或完整的 Agent 登记目录交给控制器。

```sh
sudo ./scripts/install-supabase-node.sh prepare-next-term \
  --ha-handoff /root/a-to-b.json --ha-standbys /root/standbys.json \
  --ha-output-dir /root/controller-next
```

命令用原签发密钥对应的公钥验签，检查原任期、部署、两席身份和 TLS 端点，输出单份 `takeover.json`。省略输出目录时返回含 `takeover` 的 JSON。不会延长有效期、签发新授权或切换运行服务。旧镜像缺少该子命令时需按原手动登记流程办理，不要为生成提案中断仍在续签的服务。

先完成新主本机写入口确认、管理服务和独立见证的新任期登记。将生成文件配上原控制器的凭据，放入单独的私有目录。待两席采样按新配置启动后，用 `start --runtime --ha-takeover-dir` 指向该目录安装，检查 `HA controller armed for pinned lease`。若控制器与采样同机或信任材料需要更换，按[跨任期重新登记](#跨任期重新登记)办理。

### 启用已核对的新任期配置

适用于已安装支持这些子命令的独立控制器和未当选备库。以下命令复用本机凭据，可代替前两节手动组装授权目录和采样目录的步骤。新卷替代席首次登记仍按[替代席候选资格检查](#替代席候选资格检查)办理。兼任采样的控制器和信任材料轮换须走完整登记。

1. 保留签名交接档案，完成新主 B 的本机写主确认，确认写入口不再依赖原见证续签。先[更新管理目标](ha-management.md#跨任期更新管理目标)，再[启用独立见证](ha-witness.md#为下一任期生成见证登记)。各主机单独执行，`--confirm-writer-recovered` 表示运维人员已核实这一前提，命令不会远程替你确认。
2. 在 C 上使用原生成目录启用采样和写入口。必须保留生成时的操作 ID 和 epoch。非默认状态目录追加原 `--state-dir`。

```sh
sudo ./scripts/install-supabase-node.sh activate-next-term \
  --ha-handoff /root/a-to-b.json --ha-proposal-dir /root/c-next \
  --confirm-writer-recovered
```

3. 确认新卷 A 和 C 都出现 `HA replica sampler pinned` 后，在独立控制器上执行以下命令，并确认日志出现 `HA controller armed for pinned lease`。

```sh
sudo ./scripts/install-supabase-node.sh activate-next-term \
  --ha-handoff /root/a-to-b.json --ha-proposal-dir /root/controller-next \
  --confirm-writer-recovered
```

Agent 从本机登记和签名交接重新构造配置，核对提案后，安装器在 `STATE_DIR.term.*` 私有目录中暂存新配置和沿用的凭据。预检失败时保留原服务并清理暂存目录。启用后该目录是运行依赖，含私钥，禁止上传或删除。各主机独立切换，若中途失败应先核对各服务实际任期，保持旧主隔离，勿重复激活已完成的席位。

### PostgreSQL 单席证书重载接口

具备用户级 systemd 和专用进程的部署可使用[三席联合换证](ha-joint-reload.md)。

默认关闭。仅适用于 Agent 可直接管理同一用户下 PostgreSQL 进程、运行目录和本地 `pg_ctl` 的环境。不能直接假定普通 Docker Agent 具备这一条件。

1. 预先暂存两代证书并核验双信任摘要。将 `NODE_HA_PG_RELOAD_DIR` 设置为 Agent 用户独占的绝对目录，权限 0700，内含 `data/`、`tls/` 和 0600 的 `reload.json`。文件中 `endpoint` 为回环 IP 和端口，`sha256` 为本次规范化 JSON 请求字节的 SHA-256。
2. Manager 内部方法 `ReloadPostgresSeat` 通过 mTLS 调用 `POST /internal/v1/node/ha/trust/rotation/postgres`。请求包含已暂存的 `pair`（check）、`from` 和 `to`。每步单独授权，按 current、current-dual、next-dual、next 相邻推进或反向回退。各席都完成同一阶段后再进入下一阶段。
3. 请求不会下发可执行命令或目录。Agent 核对进程、运行目录及端口，重载后用新 TLS 连接复核。回执缺失或不匹配时先停止推进，核对当前状态。仅在同一步授权仍有效时重试。

### 专用主机联动轮换与旧根退役

专用 Linux 主机使用已配置联动授权的 Agent，以及原有的三席安装和双根摘要。先确认所有投票成员、数据库复制与入口均可用。每个阶段都要在旧代仍有效时执行。尚未完成第一轮交接时，操作方需要手动准备候选。

1. 在 **Certificate rotation** 核对两代 ID 和 3/3 回执，勾选 **Joint rotation on dedicated hosts**。此模式请求包含 `joint: true`。单独 PostgreSQL 的摘要不可用于联动轮换。进入任何阶段后，含未确认步骤在内，必须保持同一模式直至原方向完成或逐步退回 0。
2. 依次预览阶段 3、6、9，按每席返回的摘要在主机上授权，执行 **Apply reviewed joint phase**。按席确认 etcd 成员和投票、Patroni、PostgreSQL、客户端刷新和入口探测。确认复制跟随和客户端已恢复后才进入下一阶段。失败时先重新预览同一目标，重放未确认步骤。若需撤销，应在旧根有效期内逆序返回 0，再丢弃候选。
3. 全部 9 步确认、无未决回执后，核对客户端和复制，选择 **Finish joint rotation → Confirm certificate replacement**。此操作只适用于独立运行且无托管 DCS 实例与维护锁的部署。Manager 重新核验三席候选文件，持久记录交接，撤销旧根。全部旧代回执到齐后，候选才成为唯一当前代。中断时重试同一对 ID。操作不可逆。若另有托管 DCS 使用原根，先按[停服切换](#停服更换整组证书)处理，托管容器不会自动重建。
4. Manager 不自动清理重载中、已完成 9 步或回执未决的候选及其当前代。联动 9 步已确认后，即使原根刚过期，也可在候选仍有十分钟以上有效期时完成交接。中间阶段过期则保持隔离，不能推断轮换成功。联动交接后的运行代不会因时钟过期而被自动擦除。启用 `HA_AUTO_PREPARE_TRUST=1` 后，后续可在到期前六小时自动准备下一代。撤销仍须明确授权。

联动接口前缀为 `/api/ha/trust-rotations/{current}/{next}/joint`，登录后携带 CSRF 并使用空请求体。依次 POST `/{goal}/preview`、`/{goal}/apply/{digest}`，检查预览中 `joint` 为 true。最终 POST `/complete` 返回 204 才表示已复核运行代。旧代移除未确认时保留现场并重试。

### Manager 分阶段轮换三席 PostgreSQL

打开 **Certificate rotation**，核对两代证书及三份双信任回执。先确认三个 Agent 均按上节部署，并保留当前证书及回退能力。目标阶段依次是 0（旧根）、3（双根）、6（新叶）、9（仅新根）。

1. 从 0 开始选择 **Preview Dual roots**。将预览中 A、B、C 对应的非空 SHA-256 分别写入本地授权文件。核对目标后点 **Apply reviewed PostgreSQL phase**。Manager 每次按序执行当前阶段剩余的 1–3 席，逐席核对回执。阶段确认后检查客户端和复制链路。
2. 依次预览并执行 **New leaves** 和 **New roots only**。回退按相反顺序选择相邻目标。不得跳阶段。仅更改 SQL 运行目录，不提升候选为全局服务证书。Patroni、etcd 和已有连接仍需单独处理。
3. 回执未确认时重新预览同一阶段。Manager 崩溃后可能需要等待最长 90 秒租约结束。未确认步骤只能原方向重放，不能直接反向操作。未回到第 0 步或仍有待确认操作时禁止删除候选。

接口前缀为 `/api/ha/trust-rotations/{current}/{next}/postgres/{goal}`。带登录和 CSRF，空请求体。先 POST `/preview`，核对 `verified`、`pending`、`seatSha256` 和 `digest`，再 POST `/apply/{digest}`。执行前重新计算计划并比对摘要。进度改变时需重新预览。

## 接管后的写入隔离与恢复

单机模式无需配置。三席模式先部署各席的签名写许可接收器和本地 SQL 写入口，再配置 `--ha-writer-gates` 和[双入口写主探测](ha-edge-admission.md)。以下参数附加到每台节点原有的 join 或 start 命令。地址仅作示例。

```sh
--ha-s3-gate 9443,10.42.1.20:443,10.42.1.10,128 \
--ha-singleton-gates 10.42.2.11,10.42.2.12,10.42.2.13,8444,8445,4
```

- 在三席写入口 IP 的 9443 端口接收来自私网四层负载均衡器 10.42.1.10 的 TCP 连接，固定转发至 10.42.1.20:443。将 `HA_STORAGE_S3_ENDPOINT` 指向均衡器的 HTTPS 域名。均衡器需使用上述固定源地址、禁用 PROXY 头、透传 TLS，使用实际 TLS 握手探活。保留证书域名与 SigV4 的 Host。禁止应用直连对象存储。
- 三席使用相同的 A、B、C 任务专用源 IP 清单。每席仅接收对应任务 IP 到本席 8444（SQL）和 8445（S3）的连接。每个端口各从原有连接上限预留 4 个名额。普通 SQL 入口拒绝这三个任务地址。单例任务需显式使用本席端口并校验证书，禁止自动发现其他席位。网络策略必须保留源 IP、阻止源地址冒用，禁止任务访问通用代理、负载均衡器和原始后端。此设置不负责启动或调度任务。
- 两类转发共享本席 SQL 写许可。许可失效会断开现有连接并拒绝重连，已经送达后端的操作需由业务方对账。监听失败会重试，不触发选主。重启沿用已保存配置。停用前先停止相关任务和流量，同时指定 `--ha-singleton-gates off --ha-s3-gate off`。
- 在采样配置中显式设置 `replica.autoRejoin` 为 `true`，新主确认任期后会尝试在本机新卷重建只读副本，复核独立见证、旧主隔离与 WAL 位置，追赶后停止影子实例。核对日志中的卷和回放位置，可按[跨机传输与受限重入](#跨机传输与受限重入)启用自动交接。旧卷保持隔离，失败时不得据此解除隔离。
- 流量迁走并进入维护后，可在管理页选择 Remove HA runtime，或以空请求体调用 `DELETE /api/ha/servers/{id}/maintenance/{key}/runtime/{run}`。使用当前维护记录及对应运行编号。整组停服后移除已安装的运行证书，保留工作区、数据卷和分配记录。204 表示完成，409 需核对维护状态，503 且错误码为 `HA_RUNTIME_CLEANUP_PENDING` 时由 Manager 续作。完成前禁止退出维护及轮换证书，重新启动前需重新安装证书。

### 随写主接管的后台任务与 Realtime

两项均默认关闭，单机安装不受影响。先在三席启用私网写入口及写许可，确认 PostgreSQL 的 `writer_hba.conf` 已加载 `ha_job_scheduler` 与 `ha_realtime` 对 `postgres` 库的 TLS 和 SCRAM 规则。旧实例升级后须按原维护流程重新加载数据库容器配置，更新 Agent 本身不会替换已经运行的数据库规则。管理员可查询 `pg_hba_file_rules` 检查两条规则。调度还需要 SQL 和 S3 的专用单例入口。

1. 按[后台任务](../../deploy/ha-singleton/README.md)和[Realtime](../../deploy/ha-realtime/README.md)分别完成角色初始化、私网、镜像和凭据配置。Manager 的 `prepare-ha-workload` 子命令仅用于本机运维，在集群模式从项目加密记录生成专用文件。通过受保护渠道交付给各节点并移除临时副本。禁止复制数据库管理员口令或 Manager 主密钥到节点。
2. 每个节点安装 Python 3.10+、Docker、iproute2 和 systemd，Realtime 另需系统 Python 的 psycopg2。三席分别执行以下命令。只使用一项时将 `both` 换成 `singleton` 或 `realtime`。检查阶段不启动容器。

   ```sh
   sudo ./scripts/install-supabase-node.sh workloads check both
   sudo ./scripts/install-supabase-node.sh workloads install both
   sudo ./scripts/install-supabase-node.sh workloads status both
   ```

3. 安装器将执行器及依赖放入 `/opt/supabase-ha-workloads`，保留 `/etc/supabase` 原始配置。重复安装会重启所选服务。双服务安装先检查两份配置，启动命令失败时回退本次文件变更并停用相应服务，修复后重试。systemd 运行状态仅代表本机进程，业务状态另查[Realtime 入口](ha-edge-admission.md#单活-realtime-入口)及任务认领记录。
4. 计算容量时，Realtime 预算应覆盖元数据池、租户连接、逻辑复制和咨询锁，其他直连预算应计入任务及其调度连接。不要将示例中的 5 个连接当成已测上限。
5. 整组维护、卸载 Agent 或销毁数据前，在所有席位执行 `sudo ./scripts/install-supabase-node.sh workloads stop both`，只安装一项时按该项停用。此操作保留配置和任务认领数据。

### 隔离单例任务

使用[单例任务启动器](../../deploy/ha-singleton/README.md)在本席专用网络上运行任务。部署前需要独占的 Docker bridge 和三席一致的专用源 IP 清单。任务容器仅能通过回环访问两条中继。启动器先探测本席 SQL 写入口，拒绝时不会启动任务。三席可选用[随写主切换的常驻服务](../../deploy/ha-singleton/README.md#随写主切换的常驻服务)。调度连接失效即停止中继和任务。一次性任务要求严格同步，认领成功后不会自动重放，已提交操作仍需对账。

### 跨节点数据库密码轮换

进入维护并排空连接，停止网关、应用和写代理，保持三席数据库运行。按[轮换与回退流程](ha-password-rotation.md)操作。

### 永久删除已停服的集群数据

退役前可先[逐席备份非空工作区和数据库卷并隔离还原](ha-seat-snapshot.md)。

先确认备份可恢复，停止单例任务，进入维护并完成 Remove HA runtime。保持维护状态，选择 Delete HA data，输入 `DELETE ` 加完整服务器 ID。此操作不可撤销。对应接口为 `DELETE /api/ha/servers/{id}/maintenance/{key}/data/{run}`，JSON 请求体为 `{"confirm":"DELETE <完整服务器 ID>"}`。

- 仅处理已初始化的 HA 数据库。Manager 先向三席请求只读预检，全部通过后才保存删除授权。每席在工作区锁内重新核对停服记录、卷归属、挂载状态和 etcd 目录身份。已授权的操作会在重启后续作，关闭管理页不能取消。
- 删除原有 PostgreSQL 数据与配置卷、etcd 成员数据和工作区。保留备份、独立恢复卷、外部对象存储、审计记录及服务器分配。若存在额外副本，需要单独纳入数据保留与销毁流程。
- 409 表示未满足条件，核对当前维护记录及三个 Agent 的版本和状态。收到 503 和 `HA_DATA_PURGE_PENDING` 时保持维护，修复不可达或归属异常的节点。通过 `GET /api/ha/servers` 的 `dataPurges` 查看正在续作的服务器和运行编号。只有三席及工作区清理均确认后才返回 204。随后单独退出维护、退役服务器、释放分配。

### 跨机传输与受限重入

此功能默认关闭。以下以 A 为旧主，B、C 为候选为例。继续使用 `--ha-takeover-dir` 的私有目录和[分布式接管实验](#分布式接管实验)中的公共字段。旧主和旧卷须始终隔离。目标机应预先登记为替代席，具备匹配的工作区、信任材料和运行中的本地 etcd 成员，使用可解析各席私有地址的项目网络。Agent 不会创建替代主机、重新分配身份或重建 etcd 多数。没有满足条件的替代节点时，只启用本地离线副本准备。

1. 给目标机单独签发 fence 客户端身份，在[独立见证](ha-witness.md)登记独立地址和指纹。分离部署时，控制器、两个采样服务、替代机各占一项。目标机还需要单独的传输客户端证书，不能复用旧主的运行证书。
2. 在 B、C 的 `replica` 中设置 `autoRejoin=true`，并添加 `export`。例如 B 可使用 `{"address":"10.42.0.12:9450","clientSHA256":"<替代机传输客户端叶证书指纹>","maxBytes":107374182400}`。C 用自己的地址。放入 `rejoin-server.crt`、`rejoin-server.key` 和 `rejoin-client-ca.crt`。防火墙只允许替代机访问。只有当选方完成离线副本准备后才监听。示例限额为 100 GiB，含传输帧。两端采用较低限额，传输不压缩。
3. 替代机使用 `role=replacement`，不填写 `replica` 或 `standbys`，关闭本地写入口。提供与原部署相同的固定镜像 ID，启用 etcd 和 standby 镜像，替代 A 时还需 seed 及 primary 镜像。将 `rejoin-client.crt`、`rejoin-client.key`、`rejoin-server-ca.crt`、`rejoin.password`、`rejoin.root-key` 放入接管目录。后两个文件分别保存原数据库密码的 43 字节无填充 Base64URL 文本与原 pgsodium 根密钥的 64 字节小写十六进制文本，均无换行。仅从可信密钥保管位置提供，不能由传输方指定。
4. 在替代机的 `replacement` 中填写 `request`、`maxBytes` 和 `sources`。请求使用本席的完整 HASwitchRequest，`action=ready`，初始 `leader`、`target` 与 `previous.Seat` 都为 A。每次拉取只按已登记的来源席位设置新主。以下是 `sources` 字段示例。

```json
[
  {"seat":"B","peer":{"address":"10.42.0.12:9450","serverName":"restore-b","peerSHA256":"<B 传输服务器证书指纹>"}},
  {"seat":"C","peer":{"address":"10.42.0.13:9450","serverName":"restore-c","peerSHA256":"<C 传输服务器证书指纹>"}}
]
```

替代机每轮尝试两个来源，无可用副本时等待 5 秒。证书与授权必须覆盖复制和启动时长，单次拉取最长 30 分钟。目标机独立检查旧席已退出注册、写主租约、时间线、同步策略和见证签名。开始导入前持久记录认领，禁止在已有 seed、standby 或 primary 记录的工作区创建替代实例。传输失败、摘要不符或启动结果不明时保留隔离卷与认领记录，重启不会覆盖或再次导入。应先核对日志、实际卷和成员身份，禁止直接清除认领后重试。

出现 `HA replacement joined as restricted replica` 表示新席已通过只读、TLS 复制和回放水位检查。它仍禁止竞选、提升和业务接流。原主不自动解锁。该路径不提供跨主机实测的恢复时间承诺。

### 替代席候选资格检查

1. 要让替代 A 参与下一轮接管，在上述配置的 `replacement` 对象内增加 `"autoCandidate": true`。默认关闭。保持 `role=replacement` 和写入口关闭，保留原任期见证，直到日志出现 `HA replacement qualified for next enrollment`。
2. Agent 核对旧主隔离、当前主库租约、三席注册与时间线、TLS 复制和当前主库的 WAL 水位。严格同步还会核对同步席。每次检查最多 30 秒，失败后等 5 秒再试，服务停止或授权到期后停止。等待期间保持禁选。已有完整加入记录时重启只恢复检查，不重复导入。若只留下导入声明，须人工排查，禁止删除或手改工作目录中的 `.replacement`、`.replacement-joined`、`.replacement-ready` 记录。
3. 按[跨任期重新登记](#跨任期重新登记)核验 B、保存签名交接证明并为新任期配置见证和采样凭据。替代 A 改用 `role=replica` 和 `replica` 配置，移除 `replacement`。将 `previous` 设为 B 的准确任期，采样请求使用 `action=inspect`、`leader=B`、`target=B`。保留原部署的 scope、清单、generation、逻辑席位、DCS、seed、primary、镜像和备库身份，A 省略 standbyId。可使用新的操作 ID 和更大的 epoch。
4. 为 A 单独配置本席签名写入口，使用同一 B 任期和替代容器的实际数据库 IP。采样和写入口会核对新卷、容器、数据库启动时间和任期。资格记录不授予写权限。只有发生新的经见证确认的主位空缺并获取一次性授权时才允许提升，接流还需要新任期的签名授权。禁止复用旧授权或手动解除 Patroni 禁选限制。

### 替代席跨过未当选的任期

例如 A→B 后，新卷 A 已通过资格检查，下一轮 B→C 由 C 当选。若新卷 A 仍是同一只读进程、同一成员租约，可继续登记为 C 的候选。

1. 在 C 保存 B→C 的签名授权。按跨任期流程更新 A 的本机写入口，`previous` 设为 C，`grantHistory` 从新卷 A 加入时的 B 开始，顺序放入每次交接签名，沿用已登记公钥。不得把历史授权复制到实时授权文件。
2. A 的采样登记也指向 C。启动时必须同时提供本机写入口配置。Agent 核对完整签名链、部署身份和 WAL 水位，按 C 的时间线检查流复制，继续用 A 初次加入时的卷、启动时间和成员租约核对身份。若写入口配置在运行中改变，接管服务停止。
3. 缺少中间签名、签名链中 A 曾经当选、成员重新注册、进程重启或回放倒退时禁止沿用这份收据。保留现场记录并重新核验恢复路径。新一轮提升仍需当前任期的独立见证和一次性预留。
4. 若后续 C→替代 A 成功，按[跨任期重新登记](#跨任期重新登记)执行 `--ha-confirm-writer recovered`。生成的本机配置保留此前的 `grantHistory`，把原签发公钥保存为仅供验签的 `historyKey`。不要手动补写公钥。最近一次 C→A 交接仍须与本机存档一致。
