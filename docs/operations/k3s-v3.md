# V3 · 独立数据库与同步高可用

V3 专用命名空间的合法流量、只读预览和分批验证参见 [网络隔离](v3-network-isolation.md)。

开发环境的故障接管验证参见 [V3 故障演练](v3-fault-drill.md)。

内嵌 etcd 的快照、Server Token 异机托管与隔离演练参见[控制面灾备](v3-control-recovery.md)。

用于已有 K3s 集群的新项目及本版 V3 单机项目的在线演进。[V3 规划](../superpowers/plans/2026-12-17-v3-elastic.md)中的标准生产拓扑还需独立保障控制面仲裁和入口冗余。未指定 --replica-node 时，P0 只有一个 PostgreSQL 实例，数据保存在指定数据库节点的 `/var/lib/sbi/elastic-pg/<操作 ID>`。节点故障会中断服务。单机、已有 HA 项目和 Manager 继续使用原入口。安装器不会购买机器或配置公网入口。

## 准备

使用独立命名空间、两个可调度节点、私有 IPv4 Pod 网段、可用的集群 DNS（cluster.local）、节点间网络和受信任的 HTTPS S3 兼容存储。预先创建存储桶。仅向受信任的管理员开放命名空间、Secret、监控和服务网络，ClusterIP 本身不隔离其他租户。安装端需要 Python 3、OpenSSL 和 kubectl。安装身份需要读取节点和命名空间、管理项目资源，以及对目标 Prometheus Pod 的 exec 权限。安装结束时检查数据库和池各有一份 10 秒内的健康样本。

两节点预载 `supabase/storage-api:v1.60.4`。数据节点另需 `public.ecr.aws/supabase/postgres:17.6.1.156` 和 `edoburu/pgbouncer:v1.24.1-p1`。应用节点另需 `postgrest/postgrest:v14.12`、`supabase/edge-runtime:v1.74.0`、`supabase/realtime:v2.102.3`、`prom/prometheus:v3.5.0` 和 `supabase/gotrue:v2.189.0`。启用第三方登录选项时使用 `supabase/gotrue:v2.199.0`。

在权限 0700 的 S3 目录中分别保存 GLOBAL_S3_ENDPOINT、GLOBAL_S3_BUCKET、REGION、AWS_ACCESS_KEY_ID、AWS_SECRET_ACCESS_KEY 文件，权限 0600，值无尾随换行。私有 CA 可另放 ca.crt。不要在命令行传密钥。

## 安装

先核对目标集群的 kube-system UID，在 Bash 中替换下列示例参数。plan 只读取配置与节点信息，不验证镜像库存或对象存储连通性。

```bash
args=(--kubeconfig /etc/rancher/k3s/k3s.yaml --authorize-cluster '<已核对的 UID>'
      --namespace lab --name shop --database-node data-a --application-node app-a
      --project-origin https://app.example.test --s3-files /etc/sbi/shop-s3)
bash scripts/install-supabase-node.sh k3s v3 plan "${args[@]}"
bash scripts/install-supabase-node.sh k3s v3 install "${args[@]}" --state /var/lib/sbi/shop-v3
```

重试时保留状态目录和原参数。单独备份数据库、对象、状态和集群 Secret。不要删除状态后重新初始化。项目证书有效期一年，需在到期前安排轮换。Realtime 使用固定镜像的租户初始化脚本适配 TLS，升级前需复验。

## 连接与观测

PostgreSQL 上限 100。PgBouncer 接收最多 256 个客户端，后端上限 32。PostgREST 事务池 16，Auth 和 Storage 会话池各 8。Storage 搜索路径由数据库角色设置。PostgREST 关闭 LISTEN 和预编译语句，更新 schema 后执行 `kubectl -n lab rollout restart deployment/shop-rest`。Realtime 需要独立长连接，使用应用节点 Pod 网段限定的 TLS 管理连接。它与监控不计入池的 32 条上限，剩余额度并非独占预留。

新装 elastic 且 `eventualTables` 非空时，主路径单副本 PostgREST 使用现有 16 条事务连接额度，读副本各维持 8 条。从 single 新演进至开启白名单的 elastic 时，只有安装默认值为 8、单副本、未接管扩缩的 REST 才会在演进预览中列出 8 → 16。演进将两份 Pod 模板摘要写入账本，随节点迁移原子修改，提交前回退时还原。未启用分流、旧迁移账本和手工配置保持原状。重装不会自动改造存量 Deployment。Manager 只管理安装器标记的初值或历史默认值，保持人工覆盖。启用 HPA 时按当前副本数与策略上限中较大者平分 16 条，单副本池不超过安装初值，变更需重新预览和确认。安装器不自动启用 ESS。

新建或新演进的 elastic 项目白名单非空时，读代理按配置的读节点总数设置每个只读 Pod 的上游 HTTP 连接上限。

| 配置的读节点 | 每个健康 Pod 的上限 |
|---|---|
| 1 台 | 8 条，与该 Pod 的 PostgREST 数据库池大小相同 |
| 2 台 | 5 条，即使只有一台健康也保持 5 条 |
| 3–5 台 | 账本记录 `readerSocketBudget=10`，按健康副本数分配。1、2、3、4、5 台健康时分别为 5、5、3、2、2 条。允许排队的连接分别为 5、5、2、2、1 条 |

配置 3–5 个读节点的新安装和新演进会额外记录 `readerQueueBudget=8`。当 3 或 5 台健康时，每台保留一条连接应对短时突发。常规连接全忙、还没有积压且突发连接空闲时才使用它。后续排队请求只由常规连接处理。切换、撤流及租约过期对两组连接同时生效。没有这个字段的旧账本继续生成原代理命令。容量报告分别用 `readerSocketsPerPod` 和 `readerQueuedSocketsPerPod` 表示总上限和可承接队列的连接数。

只调整上游 HTTP 连接池，数据库池仍为 8。已有请求继续完成，收敛期间可能短时超过新上限。超出的请求在代理等待，沿用原有超时。接管或隔离时取消在途及排队请求，正常缩容先停接再排空。空白名单与旧账本保持原行为。旧项目升级控制器后仍按账本中的代理模板校验，不要手工补写连接上限。实测取舍见 [P5 容量报告](../audits/v3-p5-capacity.md)。

启用、修改和停用 HPA 时，预览及提交都校验写库、预算、应用归属和两个应用所有运行副本的 CPU。若停用受阻，先修复 metrics-server、等待副本就绪和 60 秒内的新采样，再重做预览与确认。回退前先暂停已单独授权的 ESS，核对在途操作。独立 KEDA 与项目 HPA 不能同时控制同一应用。预览、提交和逐项写入 HPA 前核查可用的 API。已安装 KEDA 时，按命名空间和目标 Deployment 检查 ScaledObject，即使它还没生成 HPA 也会阻止冲突。无法完整读取时停止操作。购机条件见 [ESS 容量策略](k3s-ess.md)。

使用目标集群上下文执行 `kubectl -n lab port-forward --address 127.0.0.1 svc/shop-db-prom 9090:9090`。Prometheus 每 3 秒采集一次，使用临时存储。先检查 sbi_pg_up 和 sbi_pool_up 均为 1，再查看 sbi_pool_waiting、sbi_pool_backends、sbi_pool_saturation_ratio、rate(sbi_pool_transactions_total[1m])、sbi_pg_connections、sbi_pg_lock_waiting 和 sbi_pg_rollbacks_total。无副本时不应把缺失的复制延迟当作零。

## 本地复验

在隔离的 Docker 测试机准备上述本地镜像、rancher/k3s:v1.34.5-k3s1、rancher/mirrored-pause:3.6 和 cgr.dev/chainguard/minio:latest 镜像。仓库根目录执行 `TMPDIR="$PWD" python3 -I -B scripts/k3s/v3_smoke.py`。脚本启动两个特权 K3s 容器与 HTTPS MinIO，只使用独立内部网络。为离线联测使用 hostAliases 代替集群 DNS，结束时清理本轮容器和网络。连接上限单测可在 scripts/k3s 执行 `SBI_V3_POOL_SMOKE=1 python3 -B -m unittest test_v3_pool`。

## P1 · 新建同步高可用数据库

在上面的 P0 参数基础上指定两个不同的备用数据节点。三台数据机均预载数据节点所需的全部镜像，包括连接池和指标采集器。应用另占节点，控制器使用独立的管理主机或可靠的控制面。数据机应位于不同故障域，固定私网地址、节点 UID 和独立持久磁盘。禁止把它们放进弹性回收组。请勿在现有 P0 状态目录上追加副本参数。

```bash
args+=(--replica-node data-b --replica-node data-c)
bash scripts/install-supabase-node.sh k3s v3 plan "${args[@]}"
bash scripts/install-supabase-node.sh k3s v3 install "${args[@]}" --state /var/lib/sbi/v3/shop
bash scripts/install-supabase-node.sh k3s v3 watch --state /var/lib/sbi/v3/shop \
  --authorize-cluster "$CLUSTER_UID" --kubeconfig "$KUBECONFIG" --management /etc/sbi/v3/shop.json
```

在管理机预建状态父目录。安装检查两个 TLS 流复制接收端的系统标识、同步状态和 WAL 回放位置，再发布应用。安装进程退出后须持续运行 watch。首次健康采样完成前不能自动接管。可重复传入 --kubeconfig 配置同一集群的备用 API。每个项目只允许一个控制器和一个受保护的状态目录。禁止复制账本并行启动，禁止同时启用其他选主控制器。换代后不要对旧主重新执行 install。

若使用 systemd，把仓库部署至 /opt/sbi，安装 scripts/k3s/sbi-v3-ha@.service 至 /etc/systemd/system/，在 /etc/sbi/v3/shop.env 设置 CLUSTER_UID、KUBECONFIG、MANAGEMENT 三个变量。路径均需按上例设置，密钥和配置放在 /etc/sbi/v3 下并限制权限。使用 `systemctl daemon-reload` 和 `systemctl enable --now sbi-v3-ha@shop` 替代前台 watch。通过 `journalctl -u sbi-v3-ha@shop` 查看阶段和阻断原因。

管理映射为管理员持有的私有 JSON 文件。按每个数据节点的 Kubernetes UID 建立一条记录，ip 是节点 InternalIP，managementHost 是独立管理网络上对应同一主机的地址。已验证的主机公钥在 knownHosts 中以该 UID 为别名。管理登录需要能够以 root 调用 crictl、访问数据目录并停止指定容器。省略 --management 时只支持控制面可达且能证实停库的接管。

```json
{
  "<节点 UID>": {
    "name": "data-a", "ip": "10.0.0.10", "managementHost": "mgmt-a.example.test",
    "knownHosts": "/etc/sbi/v3/known_hosts", "identityFile": "/etc/sbi/v3/fence_key"
  }
}
```

### 一致性与故障边界

- 主库使用 synchronous_commit=on 和 ANY 1 (sbi_b, sbi_c)。正常提交要求主库和至少一台备库刷盘。两备均不可用时同步提交会等待。应用不得自行关闭同步提交，客户端超时需按业务幂等键核账。
- 强一致读、写后读与写入均经原 shop-pg 的 6432 访问主库，Realtime 经相同服务的 5432。两台备库只在本机 Unix 套接字接受管理查询。未向应用开放滞后读取。
- 控制器确认旧主进程退出并撤销原数据目录启动标记。无法证明旧主已隔离、任一候选身份不符、WAL 未完整回放时均不提升。两备都在场时选择回放最远且达到安全下限的候选，新安装项目原地提升候选并让另一台备库改连新主。核验新时间线、同步流和回放屏障后才允许应用连接，再切换原服务。旧账本不具备预热候选时继续走重建路径。控制器按新主代次刷新 PostgREST、Auth、Storage 和 Realtime，避免在失效的 TCP 连接上持续等待。长连接客户端需要重连，控制器不会重放业务写请求。故障期间业务会短暂中断。
- 网络分区时通过独立通道隔离，先以新主和一个同步备库恢复服务。旧主恢复后再次核验隔离凭据，使用新目录重新做物理备份，以只读备库回归。原目录保留，需预留重建空间。若整机断电导致管理通道也失联，当前实现会阻断提升，需另外接入可信电源隔离证明。
- P1 沿用现有控制器。按 [CloudNativePG 镜像要求](https://cloudnative-pg.io/docs/devel/container_images/) 核对了镜像中的 PostgreSQL 工具与 locale。其实例管理器接管启动命令，当前 Supabase 镜像还依赖迁移脚本、扩展及密钥初始化。未验证由该 Operator 直接接管的初始化和恢复流程，本轮不引入第二个选主组件。

本地模拟使用 `TMPDIR="$PWD" python3 -I -B scripts/k3s/v3_ha_smoke.py`，增加 `--partition` 测整节点业务网络中断。Docker exec 模拟独立管理链路，不验证真实 SSH 和云电源隔离。K3s 控制面和应用共用一台测试容器，演练范围仅覆盖数据层。

单独执行 `python3 -IBu scripts/k3s/v3_ha_smoke.py --management-loss` 检查无隔离回执时的阻断。仅使用本机一次性集群和缓存的 `python:3.13-slim`。先切断独立 Docker 管理网络中的探针，核对业务写入，再阻断旧主的业务网卡。管理回调在探针不可达时拒绝退役。至少观察 20 秒和三次失败，核对代次、写入口、旧主 Deployment 和两台只读备库。恢复网络后核对原写主和入口身份不变、两条登记的 TLS 同步流追平、原事务在写主和两台只读备库均可读。演练不会清除待确认的退役状态，也不证明生产 SSH 或现场隔离路径可用。

### 2026-12-17 本地演练记录

两套环境并行运行，每套为一个应用兼 K3s 控制节点、三个数据节点和独立 MinIO。每个 K3s 容器上限 2 CPU、4 GiB，所有容器共享一台 Docker Desktop。控制循环调用生产 reconcile，测试轮询间隔 0.5 秒，当时的 watch 稳态轮询间隔 3 秒。结果包含调度和探测开销，不能用于承诺生产 RTO。

| 故障注入 | 进入隔离阶段 | 进入升主阶段 | 原入口完成新写入和读回 | 控制器回到监视阶段 |
|---|---:|---:|---:|---:|
| 主库节点 eth0 分区，带外通道可用 | 14.31 s | 19.53 s | 53.39 s | 96.39 s |
| 主库 Deployment 缩至零 | 5.81 s | 39.59 s | 82.46 s | 74.89 s |

所有时间从故障注入开始。回到监视阶段表示数据库已恢复一主两备。应用层另行核对 SQL 和 REST 新写入，故两项可能先后不同。每轮核对故障前 100 笔订单、接管后的 SQL 和 REST 各一笔、旧主回归后再写一笔。原 REST 返回完整有序的 103 条记录，两备只读且均回放至 103 条，原会话刷新、对象读取、Realtime 租户健康、Prometheus 数据均通过。另测两备同时失联时提交停在 SyncRep，恢复后才完成。未运行阿里云、整机断电、真实带外 SSH 或持续高并发测试。

## P2 · 弹性只读副本

新建 P1 项目时可为允许短暂陈旧的查询指定一至五台独立 K3s 工作节点。不要使用主备、应用或仲裁节点。每个节点需预载与主库相同版本的 PostgreSQL、PgBouncer 和 PostgREST，预留足够的本机临时磁盘容纳全库基备和 WAL。此模式调度已有节点上的数据库工作负载，不改变 ESS 期望容量。P2 由同一 watch 进程的独立线程和独立状态目录管理，不参与主库选举。

沿用上面 P1 的 Bash 数组和已核对的集群 UID。低并发且同宿主机共享 CPU 时，先用一台独立读节点对照主路径。仅当 `catalog_items` 可容忍延迟，且已核对其视图、RLS 与权限依赖时，才将该表加入白名单。在第一次执行 plan 和 install 之前增加以下参数。

```bash
args+=(--reader-node read-a
       --read-policy '{"eventualTables":["catalog_items"],"upRps":100,"downRps":20,"upSamples":2,"downSamples":5,"cooldown":60,"maxLagBytes":1048576}')
```

上例保留默认阈值和两台同步备库。空白名单或省略 `eventualTables` 时，读请求回主且暂停读副本扩缩。要比较更多副本，可在新项目增加 `--reader-node read-b` 等参数。不要改写已部署项目的账本。

**五台已登记读节点共享有限 CPU 时**，可在独立新项目试用[五节点商品读取配置](../examples/v3-elastic-catalog-five.json)。相同白名单下仅把 `upRps` 从 100 调到 500。第 3、4、5 台分别要求连续两次达到 1,000、1,500、2,000 次允许分流的读请求每秒。它保留五台的扩容能力。压力下降后仍按原有空闲条件排空，调高扩容阈值不会让已有五台立即缩至三台。

仅在商品表和权限依赖允许延迟时使用。先比较同一环境的吞吐、商品和下单 P95/P99。下单变慢则保留原策略。500 来自[共享宿主机对照](../audits/v3-p5-capacity.md)，独立机器需重新测定。自有多机 P5 基线入口仍要求默认阈值和专用测试表，不能直接套用该样例。

每轮完成后等待 2 秒再采样，实际间隔还包括采集耗时。只统计读入口中允许分流的请求。连续两个样本达到每台 100 RPS 后增加一个副本，零副本时按一台计算。连续五个样本不高于缩容后每台 20 RPS 且无活动请求时排空一台，最少为零，变化后冷却 60 秒。请求计数器重置、采样缺失和冷却期不应累计触发次数。查看状态文件 `/var/lib/sbi/v3/shop/readers/checkpoint.json` 中的 rps、members 与 healthy。该文件与主库账本均需保持私有。

| 应用需求 | 集群内部入口 |
|---|---|
| 订单确认、余额、写后立即读取、写入与 RPC | 原 shop-rest:3000，固定访问主库 |
| 允许延迟的表查询 | shop-read:3000，只接受单层资源 GET 和 HEAD。响应头 X-SBI-Read-Source 给出 primary 或实际副本名 |

应用需显式选择弹性读入口。异步读取不提供写后立即可见的保证。maxLagBytes 是每次采样判断的 WAL 字节阈值，不能作为实时延迟上界。主库切换、回放暂停、系统标识或时间线不符、TLS 流复制中断、回放滞后超过阈值时撤流。无可用副本时回主，控制器停止更新后路由最多保留 20 秒。用户应通过现有鉴权网关接入，勿将内部服务和 Pod 端口直接暴露公网。

缩容按绑定的 Deployment、节点 UID 和工作负载归属核验，先撤流、等待在途请求结束，再缩到 0 并检查 Pod 消失。副本使用 emptyDir，回收时不删除节点、同步备库、主库数据或共享对象。保留空 Deployment，后续使用新物理基备。可通过 `TMPDIR="$PWD" python3 -I -B scripts/k3s/v3_read_smoke.py` 在本机隔离的五节点环境复验。

## 2026-12-18 接管与弹性读复验

原方案在两种场景中进入隔离、进入提升、完成业务核验的累计秒数分别为断网 14.31 / 19.53 / 53.39 和停库 5.81 / 39.59 / 82.46。停库期间观察到 PostgreSQL 已正常退出，PgBouncer 仍在处理旧连接，Node 指标采集器在 Pod 宽限期内仍运行。新建 HA 部署让池停止接单、采集器响应终止信号。数据库仍用原镜像的快速正常关闭方式，保留宽限期、干净停机检查及独立隔离要求。

新部署在同步备库预置连接池与采集器。候选恢复期间仅允许本地管理访问。提升前核验旧主停机、两份 WAL、回放位置与任期锁，按最长完整 WAL 原地提升。先开放复制并让幸存备库直接跟随，确认时间线、同步提交与回放屏障，再开放业务连接。旧主另行做全量重建。watch 稳态间隔调整为每次调谐完成后 0.5 秒，阶段推进不再固定等待。旧部署不会通过更新控制器自动改变 Pod，未预热的旧账本继续保留安全重建流程。

本机执行 `TMPDIR="$PWD" python3 -I -B scripts/k3s/v3_ha_smoke.py --rounds 4`。一个应用兼控制节点、三个独立数据节点，在同一集群连续交替停库与断开当前主机业务网络。测试前先断开两台同步备库，确认真实提交等待 SyncRep，恢复连接后才收到确认。下表为从故障注入开始的累计秒数，列间之差为阶段耗时。

| 轮次 | 开始隔离 | 开始选举 | 开始提升 | 重连幸存备库 | 开始切路由 | 路由就绪 | REST 提交并读回 | 额外 SQL 及 REST 核验 | 一主两备恢复监视 |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 停库 1 | 0.96 | 4.50 | 5.59 | 7.94 | 8.75 | 12.00 | 12.35 | 13.07 | 20.10 |
| 断网 2 | 5.00 | 7.17 | 9.08 | 12.51 | 13.99 | 17.27 | 19.86 | 21.34 | 41.55 |
| 停库 3 | 0.43 | 4.95 | 6.84 | 9.96 | 11.87 | 15.42 | 16.90 | 17.80 | 23.41 |
| 断网 4 | 5.60 | 6.97 | 8.09 | 10.15 | 11.12 | 13.68 | 16.36 | 17.73 | 160.56 |

REST 指标从注入故障到通过原业务入口读取已确认的全部订单、提交一笔新订单并再次读取完整结果。旧版本还等待 Storage 容器就绪后才从该容器测试 POST。新探针从应用节点直接访问相同 REST 服务，仅重试 GET，不重放 POST。额外核验包括检查服务 UID、查询新主、插入下一笔 SQL 订单并通过 REST 读回。两种统计口径和实验环境均有差别，不应将四次本地观测视作时延上限。

每轮旧主回归后再增加一笔记录，分别核验新主、两台只读同步备库和 REST 结果，累计 412 笔。四轮原会话、文件读取、Realtime 租户和指标验证通过。第 4 轮旧主重新加入后出现 TCP 建连超时，约 133 秒后由容器自动重试成功。后续将基备的连接超时限定为 4 秒，全量传输仍不设此限制。可加 `--partition --delay-rejoin` 在模拟环境中单独阻断返回节点的数据库连接，观察超时后的自动恢复。

P2 五节点独立演练使用 1 个应用节点、3 个数据节点和 1 个专用弹性读节点。测试策略为扩容阈值 3 RPS、缩容阈值 1 RPS、连续样本数 2 和 3、冷却 2 秒、允许回放差距 65536 字节。通过真实 HTTP 请求触发扩容，校验写请求返回 405。暂停回放后主库插入第二笔订单，旧副本仍只有一笔，读入口已回主并返回两笔。恢复回放后读入口重新指向弹性副本，仍返回两笔。停止压力后读副本排空并缩到零，原有两台同步备库均处于 quorum。该演练与四轮接管分别执行。

追加断网演练使用 `--partition --delay-rejoin`。从注入故障起，4.23 秒开始隔离，5.69 秒选举，7.26 秒提升，11.61 秒重连幸存备库，12.52 秒开始切路由，15.54 秒路由就绪，18.15 秒原 REST 写入并读回，18.82 秒完成额外 SQL 与 REST 核验。模拟旧主恢复管理网络后仍不能访问 5432，观察到基备自动重试才解除阻断，42.26 秒恢复一主两备监视。103 笔订单、旧主只读、两路 TLS 同步复制、原应用和指标均通过。该轮使用独立集群，故障条件与前四轮不同。

## P3 · 主库升配、独占迁移和回退

适用于安装了本版冻结保护的三数据节点 V3 HA。目标是已经纳管的独立同步备库。选择有足够资源的工作节点，提前通过调度策略将其他业务隔离。控制器按节点 UID、IP、工作负载归属、其他活跃 Pod 和可分配资源核查，允许 kube-system 组件。需要跨命名空间列出 Pod 的权限。迁移不会购买机器、调整宿主机规格、给节点永久添加污点或更改数据库连接预算。单机和旧版 HA 不会被自动改造。

### 执行

选择维护窗口。先确认两路 TLS 同步复制、磁盘余量和异地备份。主库所在卷要容纳额外一份全量物理备份、WAL 及旧主回归的新数据目录。临时停止对应项目的 watch，以便迁移命令独占同一状态目录。此时该项目的自动故障接管暂停。若由 systemd 管理，执行以下命令，按实际环境替换变量。预览不会修改数据库。

```bash
move=(bash scripts/install-supabase-node.sh k3s v3 migrate)
state=(--state /var/lib/sbi/v3/shop --authorize-cluster "$CLUSTER_UID" --kubeconfig "$KUBECONFIG")
target=(--target data-b --cpu-m 1000 --memory-mib 1024)
systemctl stop sbi-v3-ha@shop
"${move[@]}" plan "${state[@]}" "${target[@]}"
"${move[@]}" apply "${state[@]}" "${target[@]}"
systemctl start sbi-v3-ha@shop
```

示例把候选 PostgreSQL 的资源请求从 500m 和 512Mi 提高到 1 核和 1Gi，并设置同值上限。原实例只有请求，未设上限。应按实际峰值和内存余量选择数值。先备份再仅重建目标备库 Pod，保留数据目录，确认两备重新进入同步状态。随后弹性读入口撤流，主库限制为本地管理和复制连接，关闭客户端会话，拒绝未决两阶段事务。应用连接会中断，客户端必须按业务幂等键核实结果。冻结期间不支持并行的本地管理写入、定时写任务或其他控制器。

使用 pg_basebackup 的流式 WAL 和 SHA256 清单，pg_verifybackup 校验文件及备份所需 WAL。按系统标识、时间线、刷盘下限、两备回放位置及新时间线分叉点核对切换。停库必须正常完成并撤销旧目录启动凭据。只允许指定且 WAL 最完整的目标晋升。恢复业务前检查同步复制和迁移前后的表级行数及 SHA256 摘要。核账扫描 postgres 库普通持久表，包括分区叶表、Auth、Storage 元数据，排除系统、临时、扩展自管和 Realtime 内部表。其他库、序列、DDL 依靠物理 WAL，外部对象内容不参与表核账。业务 unlogged 表或无法编码的列会阻断迁移。全表扫描会增加停写时间。

### 中断处理

- 迁移命令以状态目录为准。重新取得独占锁后，执行 `"${move[@]}" resume "${state[@]}"` 继续。恢复 watch 也会先续跑已经登记的迁移。若要取消，应在恢复 watch 前处理。
- 在 backup、resize 或 freeze 阶段可用 `"${move[@]}" cancel "${state[@]}"` 取消，恢复原连接规则和候选资源。进入 stop 及之后只能先处理阻断原因并续跑，禁止直接启动旧目录或绕过核账。
- 完成后若没有其他换主，暂停 watch 并执行 `"${move[@]}" rollback "${state[@]}"`。从当前主库再次备份并核账，选择已经重建、追平的原节点反向切换，保留新写入。成功后立即恢复 watch。只支持最近一次迁移的反向切换。
- 物理备份保留在源节点的持久卷 backups 子目录。路径和校验摘要见私有账本的 migration 或 lastMove 字段。请单独管理保留周期、异地副本、密钥和恢复演练。同盘备份无法抵御整盘丢失，备份 WAL 校验也不等同于持续归档。

本地隔离复验命令为 `TMPDIR="$PWD" python3 -I -B scripts/k3s/v3_move_smoke.py`。

### P3 本地复验记录

在两个独立的 Docker 四节点集群中分别完成 A → B → A。每次先写入 100 笔订单，升配 B 并正向迁移，通过原 REST 服务新增第 101 笔。反向切换到重新同步的 A 后读到第 101 笔，再提交第 102 笔。每次切换冻结期间的额外写请求均被拒绝，主库中没有该测试记录。两轮均验证原 REST 完整订单列表、两备恢复状态和记录数。第二轮还在写入隔离后模拟中断，取消并核对资源恢复，再在同一集群完成上述双向切换。K3s 测试 335 项通过，节点安装冒烟和 6 项管理测试通过。未运行云端测试或大库性能测试。

## P4 · 标准配置与在线演进

本版新增可演进的 V3 单机入口，保留原 Compose、起步版和 V3 独立应用部署命令。在线演进适用于通过本版 `single` 配置安装的 K3s 项目。已有 Compose、旧版 V3 独立部署、非托管数据库不能直接复用这个流程。单机仍需要外部 S3 兼容存储。不要把唯一一份对象存储放在需要容灾的数据机上。

| JSON 配置示例 | 已纳管节点 | 项目布局 |
|---|---:|---|
| [single](../examples/v3-single.json) | 1 | 应用、连接池、监控和数据库同机，尚无同步保护 |
| [ha](../examples/v3-ha.json) | 4 | 原机继续作主库，两台专用备库，一台应用节点 |
| [elastic](../examples/v3-elastic.json) | 5 到 9 | HA 加一至五个独立的弹性读节点，示例登记两台，白名单为空，默认保持主库读取 |
| [elastic 商品读](../examples/v3-elastic-catalog.json) | 5 | 仅为允许延迟的 `catalog_items` 配置一台弹性读节点。启用前检查表与权限。订单、余额和 RPC 继续走主路径 |

这里的台数仅描述工作负载。K3s 控制面仲裁、应用入口冗余和独立管理网络仍要单独规划。演进命令不购机，不代替节点注册，也不会自动创建多个应用入口。新节点加入同一 K3s 集群后按上文预载离线镜像。所有 profile 使用版本 1，指定已有节点名，按实际环境修改域名、项目、命名空间和 S3 输入目录。禁止把密码、密钥、kubeconfig、集群授权或状态目录写进 JSON。命令行不能覆盖 profile 中的项目参数。

### 单机安装

在安装机上设置已核对的 CLUSTER_UID 和绝对路径 KUBECONFIG，准备命名空间与 S3 输入文件。将单机与目标配置分别保存到下列路径。预览只查看计划和集群，安装成功后保留唯一的本地私有状态目录和原始凭证。

```bash
v3=(bash scripts/install-supabase-node.sh k3s v3)
auth=(--authorize-cluster "$CLUSTER_UID" --kubeconfig "$KUBECONFIG")
state=(--state /var/lib/sbi/v3/shop)
"${v3[@]}" plan --profile /etc/sbi/shop-single.json "${auth[@]}"
"${v3[@]}" install --profile /etc/sbi/shop-single.json "${auth[@]}" "${state[@]}"
```

### 从单机演进

应用域名、项目、原数据库节点、OAuth 选项、S3 配置保持一致。此操作搬迁已有应用 Pod，沿用当前 Functions 版本，不在本次迁移中发布代码。确认源节点磁盘有额外全量物理备份空间，目标节点有基备及 WAL 空间。保持原控制面可用，并在维护窗口执行。

```bash
target=(--profile /etc/sbi/shop-elastic.json)
"${v3[@]}" preview "${target[@]}" "${auth[@]}" "${state[@]}"
"${v3[@]}" evolve "${target[@]}" "${auth[@]}" "${state[@]}"
```

完成后按 P1 配置并启动该项目唯一的 watch 常驻服务，仍使用原状态目录。控制器取得同步采样后才具备自动接管能力。P2 的独立读入口用于允许延迟的请求，写入和强一致读继续使用原入口。重复执行相同目标的 evolve 返回已有进度或完成状态，不创建第二套主备。改变拓扑需另行规划。

### 数据保护和中断处理

1. 单机安装记录资源 UID。预览核对集群、项目、服务和凭证，拒绝同名资源替换。开始演进时将物理备份写在原主持久卷，校验文件摘要和备份 WAL。异地备份仍需单独保留。
2. 原主在线接收业务，新增两个独立 TLS 物理备库并验证回放。再迁移应用及监控，保留原有 Service 和 Secret。Pod 重建期间客户端可能需要重连，Realtime 保持单活。
3. 最后暂时阻断应用连接，清理原会话，拒绝未决两阶段事务，启动同步提交并核验两备、时间线、WAL 和表摘要。核账范围和 P3 相同，耗时随数据规模增长。业务请求超时需按幂等键核对，不应盲目重放。
4. 提交前失败会尝试撤回候选、恢复原应用和连接规则，继续使用原主的最新数据。账本记录 cancelled 后可重试 evolve。旧候选目录保留，重试使用新目录。原卷 backups 与账本中的备份信息需纳入保留策略。
5. 跨过 committed 后不再允许降级为单机。此时错误通过 resume 补完开放连接、读入口安装等剩余步骤，不回放旧备份。如进程突然退出或自动回滚受阻，排除阻断后使用下面命令，二者择一。控制面不可达、凭证被替换或来源身份不符时先恢复可信环境，禁止清空状态目录重装。

```bash
"${v3[@]}" resume "${auth[@]}" "${state[@]}"
# 仅在提交前明确取消
"${v3[@]}" rollback "${auth[@]}" "${state[@]}"
```

本地复验使用 `TMPDIR="$PWD" python3 -I -B scripts/k3s/v3_evolve_smoke.py`。演练在 Docker 内部网络从一个 K3s 节点启动，部署后加入四个节点。MinIO 独立运行，未连接云端。

### P4 本地联测记录

2026-12-18 最终一轮在同一集群贯穿以下步骤。测试直接调用安装器模块和生产控制器调谐函数。使用独立 Docker 网络、测试用 HTTPS MinIO、固定镜像和 hostAliases，未验证真实云主机、systemd 进程守护、跨可用区或整机断电。

| 阶段 | 结果 |
|---|---|
| 单机 | 仅一个 K3s 节点，原 REST 可读 100 笔订单，取得登录会话并上传对象 |
| 演进预览 | 加入四个工作节点，预览前后账本不变 |
| 提交前注入异常 | 两备进入同步后抛出异常，自动回到原单机，保留原凭证和服务，原入口新增第 101 笔 |
| 提交后注入异常 | 模拟读入口安装中断，拒绝取消同步保护，resume 后重复 evolve 无重复创建。原登录、对象和 Realtime 通过，原入口新增第 102 笔，两备回放完成 |
| 弹性读 | HTTP 请求触发从 0 到 1，暂停回放并写入第 103 笔，落后副本被撤流，主库返回完整记录。恢复回放后重新分流，空闲后排空并缩至 0 |
| 接管 | 将原数据库 Deployment 缩至 0，控制器选择同步备库提升，原节点以只读备库重建。通过原 REST 提交并核对全部 104 笔，两备分别核对记录数 |
| 回归 | 353 项 K3s 测试通过，含连接池 Docker 测试。节点安装冒烟和 6 项节点管理测试通过 |

调度补丁核验 UID、项目归属和完整期望配置，允许 Kubernetes 更新运行状态。冻结时池可能暂时缓存登录错误，Storage 可能重启。回滚和演进完成前检查 Realtime 租户健康，避免仅凭端口开放判定业务恢复。

## P5 · 备份、时间点恢复与故障演练

需要把 Storage 对象、用户函数、Manager 及凭据与数据库恢复点关联时，请按[联合备份与隔离恢复](v3-joint-recovery.md)操作。

### 适用范围

支持本版 V3 single、同步 HA 和弹性 HA，包括完成演进的项目。沿用 PostgreSQL 17、16 MiB WAL 段及现有项目密钥。旧 Compose、起步版、P0 独立部署仍使用各自原流程。恢复命令创建临时、只读、无 TCP 数据库监听的独立 Pod。没有改写生产数据目录、提升恢复库或更改原 Service 的操作。

在管理机准备独立于数据节点的加密持久卷。每个项目使用单独的仓库，目录由运行账户持有且权限为 0700。压缩包和 WAL 含完整业务数据，校验摘要不能替代加密、签名或异地不可变存储。独立保护原项目状态目录、K3s Secret 和对象存储版本。恢复需要同一集群、命名空间和原来的不可变数据库密钥，Storage 的对象内容不在 PostgreSQL 物理备份内。

### 运行与校验

```bash
recovery=(bash scripts/install-supabase-node.sh k3s v3 recovery)
opt=(--state /var/lib/sbi/v3/shop --authorize-cluster "$CLUSTER_UID"
     --kubeconfig "$KUBECONFIG" --repo /srv/sbi-backups/shop)
"${recovery[@]}" backup "${opt[@]}"
"${recovery[@]}" list "${opt[@]}"
# 将上一步返回的 ref 填到 SET_ID
"${recovery[@]}" archive "${opt[@]}" --set "$SET_ID"
"${recovery[@]}" verify "${opt[@]}" --set "$SET_ID"
"${recovery[@]}" watch "${opt[@]}" --interval 300 --full-every 86400
```

也可将 [备份服务](../../scripts/k3s/sbi-v3-backup@.service) 安装到管理机 /etc/systemd/system，复用 P1 的 /etc/sbi/v3/shop.env 和 /opt/sbi 目录。先挂载 /srv/sbi-backups，确认运行账户能读状态文件、执行 kubectl，运行 `systemctl daemon-reload` 和 `systemctl enable --now sbi-v3-backup@shop`。不要重复运行两个归档服务。查看 `journalctl -u sbi-v3-backup@shop`，监控 backup blocked、最近一次成功的 end 与仓库及源盘可用空间。归档服务与选主服务分别运行，前者只读原子发布的项目状态，不持有选主锁。

- backup 创建全备并关闭当前 WAL 段。archive 在同一条时间线上追加完整段，记录保守的 UTC 可恢复窗口 start 至 end。源库额外提交一次只分配事务 ID 的事务，供低流量时回放识别时间边界。按块传输，检查段位置、系统标识、大小与 SHA256。恢复前重新核验全部文件，恢复 Pod 解包后再次执行 pg_verifybackup。
- watch 默认每次成功或失败后等待 300 秒，每 86400 秒或发现换主时建立新全备。归档只在原主和两路同步复制健康时进行，单机除外。新旧时间线各自保留，不能拼接。故障期间至新全备成功前可能存在恢复窗口缺口。watch 不调整同步提交，不建立永久复制槽，不保证固定 RPO。
- 本版按周期拉取关闭的 WAL 段。默认 wal_keep_size 为 256 MiB，高写入时应按峰值 WAL 量、导出时间和允许断连时长调整保留量与间隔。若 WAL 已被回收、缺失或损坏，禁止手动补空文件或改清单，排查后执行新 backup。归档目录和源节点物理备份均不会自动清理。预留源盘全备、临时压缩包和 WAL 空间，并在已核实其他备份可恢复后按保留策略管理。
- 归档状态通过仓库排他锁保护。生产建议定期 verify 并演练真实回放。归档期间的 list、verify 或 restore 可能因仓库正在写入被拒绝，待当前周期结束后再试。

### 同名主库升级后的备份链

仅在已缓存两版审核镜像的本地 Docker 环境运行 `python3 -IBu scripts/k3s/v3_pg_upgrade_smoke.py --output /绝对路径/新报告.json`。命令新建隔离集群和私有备份目录，按受管服务的 PostgreSQL 滚动顺序升级双备，排空 Realtime 后升级主库，再恢复 Realtime。仅测试数据层构建变化，不执行整套应用换版或生产接流。

[本地记录](../audits/v3-pg-upgrade-chain.json)使用 Linux ARM64、K3s v1.35.2-k3s1，核验真实运行镜像，Supabase PostgreSQL 17.6.1.136 → 17.6.1.156，两版均为 PostgreSQL 17.6。首次演练因 Realtime 只有配置 ID 触发阻断。复跑使用已有离线镜像摘要登记流程，保留身份检查。主库名称、Deployment UID、数据库系统标识、代次和时间线未变。旧备份拒绝追加，新构建在 24 小时轮换期内自动新建全备，两条链各归档 3 个 WAL 段，分别移走一段均被拒绝。恢复文件后，两次隔离只读恢复分别用时 9.338 和 6.914 秒，读到预期的 `1,2` 和 `1,3,4`，原库始终为 `1,3`。实际业务切流与跨大版本升级不在该演练内。

### 按时间点只读恢复

选择 list 中覆盖故障前时间的一个备份集。时间采用数据库时钟，显式使用 UTC 的 Z 后缀，精度最高到微秒。目标工作节点提前导入数据镜像并准备足够的临时空间，至少覆盖压缩包、解压后的数据库和归档 WAL。生产优先选择独立可信节点。

```bash
"${recovery[@]}" restore "${opt[@]}" --set "$SET_ID" --target "$TARGET_UTC" --node restore-a
# 将输出的 pod 名称填到 POD，在恢复库内执行只读核账
kubectl --kubeconfig "$KUBECONFIG" -n lab exec "$POD" -- psql -X -h /tmp -U supabase_admin -d postgres \
  -c 'SELECT pg_is_in_recovery(), pg_get_wal_replay_pause_state(), pg_last_xact_replay_timestamp()'
# 核账、导出完成后再移除该临时副本
"${recovery[@]}" cleanup "${opt[@]}" --pod "$POD"
```

仅在 PostgreSQL 处于恢复暂停状态、时间符合要求、没有 WAL 接收端且事务只读时才报告成功。失败时也可从标准错误取得已创建 Pod 的名称。临时 Pod 使用 emptyDir，删除或节点丢失都会丢失该副本。核账前不要恢复回放或提升。业务回填需要另外核对外键、对象版本和目标时间后的合法写入。整集群丢失、异地接管和生产流量切换仍需独立演练。

本地 HA 演练从注入故障计时，逐轮要求原 REST 入口提交并读回小于 20 秒。用未舍入的秒数判定。恢复链演练即使超时仍会继续核验两条时间线，最后拒绝放行。持续下单演练单独用发压端第一笔符合条件的交易计时。双备重建时间另报。

### 2026-12-18 本地多节点记录

在仓库根目录执行 `TMPDIR="$PWD" python3 -I -B scripts/k3s/v3_recovery_smoke.py`。内部 Docker 网络中部署 1 个应用兼控制节点、3 个 PostgreSQL 数据节点和 1 个独立恢复节点，每个 K3s 容器上限 2 核 4 GiB，另有本地 MinIO。使用测试命名空间和一次性数据，演练结束删除测试容器与临时仓库。

商城短测通过实际 PostgREST 发请求，1000 个 JWT 用户，5 万商品，10 万历史订单。商品列表、个人订单和事务下单各占 50%、30%、20%。每个并发客户端完成 20 次请求。下表取最终完整演练的结果。压测与故障注入依次进行，没有测故障期间的持续峰值。

| 并发 | 请求数 | 成功请求/秒 | P95 毫秒 | P99 毫秒 | 失败 | 持续秒数 |
|---:|---:|---:|---:|---:|---:|---:|
| 12 | 240 | 747.11 | 52.23 | 83.83 | 0 | 0.32 |
| 48 | 960 | 1608.80 | 81.20 | 127.03 | 0 | 0.60 |
| 96 | 1920 | 1558.08 | 182.48 | 320.29 | 0 | 1.23 |

核对全部 624 笔新订单的 UUID、用户、商品、金额摘要以及逐商品库存。首次全备和归档 10.73 秒，追加归档后仓库 64,862,688 字节，包含 3 个 WAL 段。此时数据库时钟比归档 end 晚 1.263 秒，仅为一次手动切段后的观测。故意移走 WAL、篡改 WAL 和压缩包、请求窗口外时间均被拒绝。

| 场景 | 实测秒数 | 核验 |
|---|---:|---|
| 误删前恢复 | 6.96 | 原库保留记录 3，隔离副本恢复出 1、2 |
| 主库停机 | 14.14 | 原 REST 提交并读回，20.92 秒恢复双备监视 |
| 当前主机网络分区 | 16.01 | 原 REST 提交并读回，52.11 秒恢复双备监视 |
| 换主后重用旧时间线备份 | 8.58 | 恢复出 1、2，拒绝向旧链追加新主 WAL |
| 新时间线独立全备及恢复 | 6.81 | 恢复出 3、4，原库仍为空 |

恢复秒数包括校验、传输、回放和只读核账，不含人工业务回填或切流。双备同时断网时真实提交停在 SyncRep，恢复连接后才确认。两轮自动接管后，206 笔故障演练订单及 624 笔商城订单均未发现丢失。旧主只读回归，两路 TLS 同步复制、登录、对象读取、Realtime 和监控检查通过。带外隔离用 Docker exec 模拟。没有新增云资源费用。上述数据不代表生产容量、最坏 RPO、跨可用区延迟或云端单位成本。

另用 `TMPDIR="$PWD" python3 -I -B scripts/k3s/v3_single_recovery_smoke.py` 在只有一个 K3s 节点的 V3 single 项目复验。第二个归档周期沿用原备份集，目标时间后没有新的业务事务。删除原表数据后，临时库恢复出两条记录，原表仍为空。369 项 K3s 测试、节点安装冒烟和 6 项节点管理测试通过。

## 双节点集群运行时升级与回退

在项目的 **Actions → Update Supabase runtime** 打开 **Release scope**。REST 和 Edge Runtime 保留原来的独立升级流程。选择 **PostgreSQL, Auth, Storage and Realtime** 后先预览，确认每个部署的目标镜像，再在维护窗口内执行。切换范围会清除审批。已经在目标版本的组件会跳过。

| 组件 | 支持的来源 | 目标 |
| --- | --- | --- |
| PostgreSQL 主备 | `supabase/postgres:17.6.1.136` | `public.ecr.aws/supabase/postgres:17.6.1.156` |
| Auth | `public.ecr.aws/supabase/gotrue:v2.194.0` | `supabase/gotrue:v2.199.0` |
| Storage | `supabase/storage-api:v1.60.4` | `public.ecr.aws/supabase/storage-api:v1.67.20` |
| Realtime | `supabase/realtime:v2.102.3` | `supabase/realtime:v2.120.3` |

两套 PostgreSQL 镜像均使用 PostgreSQL 17.6。该流程只切换兼容构建，不执行跨大版本数据转换。仅适用于 V3 单机演进完成、有一台同步备机、尚未发生主备切换的双投票节点项目。带见证节点、读副本、活动迁移、工作负载自动扩缩或未在表内的版本会被拒绝。实际演练使用 mixed 备机。

1. 提前完成 V3 备份和数据库身份登记，保留独立的异机备份。核对项目日志、主备节点、不可变凭据和 TLS 同步状态。升级不会写入缺失的身份标记。使用可信离线包将当前和目标镜像预载到所有可能运行它们的节点，保留旧镜像。节点库存检查按镜像标签进行，导入前需校验离线包摘要。
2. 安排短暂停写和连接重试。每次执行前主库所在卷的可用空间需大于数据目录占用的两倍再加 1 GiB。Installer 执行物理备份并使用 `pg_verifybackup` 校验，在项目日志的 `runtimeBackups` 中记录路径和摘要。快照保存在主库同一卷的 `backups/`，不会自动清理。按保留策略单独管理容量和异机副本。
3. 升级依次切换备库、主库、Auth、Storage、Realtime。每次变更数据库后都等待同步复制和 WAL 回放。完成后核对实时租户健康、部署和数据库身份。通过 API 验证应用读写、登录、对象和自定义函数。
4. 需要恢复时选择 **Roll back database and services**，重新预览并确认。只允许撤销最近一次成功升级，要求部署仍和升级完成时一致。回退按相反顺序切换程序，沿用当前数据目录和兼容的数据库迁移，保留升级后的业务写入。不会回放旧快照、删除对象或替换函数。
5. 健康检查失败时，仅在身份、复制、部署内容和代次都能确认时反向撤销已确认的修改。若出现未知写入结果、身份冲突或中断，保留快照和 `runtimeRelease` 记录。看到 `applying` 或 `blocked` 时，先核对主备、现场部署和备份，禁止直接清除日志或覆盖数据目录。

### 隔离验证

准备[官方初始化 SQL 缓存](official-template.md)、上述两套镜像及本章 Docker 联测依赖，运行 `python3 -B scripts/k3s/project_services_smoke.py`。该脚本创建内网中的两个临时特权 K3s 容器和 HTTPS MinIO，测试升级、回退、再次升级和一次模拟健康检查失败。每个阶段检查原会话、对象内容、Realtime、REST、备库业务行、函数鉴权、Secret 和 ConfigMap。脚本不使用宿主机的 kubeconfig。

## Manager 集群状态分离

集群 Overview 与 Servers 的 Cluster health 从项目节点守护进程读取同一次采样。只有标准 V3 绑定且可访问服务器清单的项目提供在线数据。监控快照、旧守护进程和无读取权限的环境可能只显示 Unknown。超过 60 秒的样本显示 Stale，变更期间不沿用上一次健康结果。此接口只做观测，禁止用作故障切换授权。

| 项目 | 核验依据 |
| --- | --- |
| etcd quorum | 本机 K3s 的 127.0.0.1:2381/readyz/linearizable_read 与 API Server 的 /readyz/etcd。数字为 Kubernetes 登记的 etcd 节点数，不代表在线票数。缺少本机检查端点显示 Unknown。 |
| Controller holder | 配对控制器的受信 Secret UID、项目绑定、任期和持有者。Recorded 是最后登记值，不能证明进程存活。不会触发选举。未部署配对控制器时不能从主库或 VIP 推断持有者。 |
| Database writer | 核对项目 Service、唯一就绪地址、Pod、ReplicaSet、Deployment、节点、数据库系统号及可写状态。 |
| Synchronous replicas | 使用备份链的登记拓扑、TLS、复制流与 WAL 重放检查。两数据节点必须有一条，三数据节点必须有两条。 |
| HAProxy gateway | 项目专用冗余入口及其内部健康检查。Not deployed 仅表示未部署这套入口，不判断已有外置 443。 |
| External probe | 仅认独立监控提供的最近一次项目回执，不从网关、VIP、NodeReady 或数据库状态推断。 |

身份不一致时停止采样，显示 Verification stopped 和所在阶段，后续项保持未知。原有写入、围栏、见证及自动接管检查独立执行。双节点无独立见证时仍然禁止自动接管。升级时同时更新标准包、节点守护进程、项目服务和 Manager。回退展示可恢复旧版本，不涉及项目账本或业务卷变更。

### 可选外部探测回执

在集群外通过真实域名和受信 TLS 探测指定项目的业务响应。由已授权的本机监控接收器核实来源后，原子写入 /var/lib/sbi-starter-join/probe-<operation>.json，文件必须由 root 持有，权限 0600，禁止符号链接。未接入独立监控时不创建文件。严禁将凭据、响应正文或控制器随机标识放入回执。样例中的 at 是探测时刻的 Unix 秒数，host 为项目绑定的 HTTPS 主机名，identity 来自可信项目登记。建议每 30 秒更新一次。超过 60 秒判为过期，超前超过两秒或绑定不符会阻断采样。

```json
{
  "identity": {
    "cluster": "<kube-system UID>", "namespace": "shop", "namespaceUID": "<namespace UID>",
    "name": "shop", "operation": "<operation>", "keysUID": "<pg-keys UID>"
  },
  "host": "api.example.test",
  "at": 1798192800,
  "ok": true
}
```

### 商城对照、读路由和计划迁移

仅在独立 Docker 测试机执行。使用本地已备好的固定版本镜像、内部网络、一次性特权 K3s 节点和合成凭据。下例按总纲建立一个应用节点、三个数据节点、两个读节点。所有输出均须使用新文件名。可选 --bind-images 将镜像归档目录只读挂载给临时节点。大镜像归档可通过 TMPDIR 放在有足够容量的外接盘。Docker 虚拟盘仍需单独检查。

```sh
python3 -IB scripts/k3s/v3_compare.py --seconds 30 --readers 2 --move --output /tmp/v3-shop.json
```

1. 非零时长先跑 12、48、96 并发的原始 3,120 次请求，核对 624 笔新增订单。主路径和分流路径各档单独创建同源的 5 万商品和 10 万历史订单，使用相同 1,000 个用户、流量配比和历史时间。仅商品表走读路由。默认 100/20 RPS、2/5 次采样、冷却 60 秒、1 MiB 差距，不修改线上策略。
2. 每档固定测量时长，窗口内完成的请求用于计算成功 RPS 和延迟。窗口结束后完成最后一批，保留全批次的 50/30/20 配比。两组吞吐不同允许完成笔数不同。省略 --seconds 则两组各跑一次固定数量短测。读节点另行预热，不能将结果解释成冷启动耗时。读负载发生器在应用集群内，共享宿主机，不代表真机容量。
3. 核对订单 UUID、用户、商品、金额的摘要以及逐商品库存。旁路文件 .orders.jsonl 保存每档请求，数组为轮次、客户端序号、轮内序号、下单 UUID（读请求为空）、结果。失败、超时和未知来源阻断放行。每档资源窗口包含客户端启动、批尾和指标刷新。CPU 与写入字节为节点 cgroup 合计，磁盘平均等待来自 Docker 虚拟机块设备，不能归因于单个容器。Prometheus 采样峰值不代表瞬时峰值。传入 --hourly-cost 指定整个配置的每小时总价，按测量窗口内每千次成功请求估算，否则为 null。无需购机。
4. 核账后暂停异步读副本回放，写入区分新旧数据的标记，验证陈旧副本退出、请求回主、追平后重新接流。等待读节点全部排空，再确认两台同步备库仍在。只有这些检查成功才输出总报告。实验仅暂停读副本回放，不停止主库。
5. --move 在排空后执行计划升配、迁移、反向切换。核对迁移前后表摘要、WAL 亲缘、新订单及同步副本，单独写出 .move.json。freezeToRestReadSeconds 从进入冻结步骤到首次观测原 REST 入口可读，是观测上界。此项不等同业务恢复时间。随后运行混合服务验证。仅需混合服务检查可用 --services，验证 REST、Auth、Storage 并发成功、后端连接和 Prometheus 采样。

加 `--diagnose` 会在同一实验集群额外创建一个发压节点，在两条路径各自的三档后使用新的同源表，从该节点重复 96 并发。只给实验 Pod 注入本次合成 JWT 所需的单个 Secret 字段，随集群销毁。每组的 `dedicatedClient96` 单列该档，三档小计不变。对比 `nodes.app`、`nodes.db` 和 `nodes.meter` 的 `cpuSeconds` 与 `throttledPeriods` 可以定位客户端与应用争用。Docker Desktop 的节点共享宿主机，独立发压节点不能替代独立物理压测机。实测见[读分流复验](../audits/v3-performance-scaling-upgrade.md)。

只需三组独立发压结果时，使用 `--dedicated-only --seconds 30`。该模式保留初始化突发、预热、核账和回放验证，跳过同机三档。两组 `stages` 为空，订单看各独立档的 `verified_orders`。

要分开观察副本维护、巡检和连续分流的开销，使用 `--isolate --seconds 30`。此选项包含 `--dedicated-only`，采用常驻控制器每轮结束后等待 2 秒的间隔。增加两档独立表。`split.warm96` 是同一集群的第二个分流窗口，`primary.replicationOnly96` 全部走主路径，保留 WAL 复制，实验客户端不调用读巡检，路由租约自然到期。前后核对两条异步复制流的名称、进程和启动时间。此档只用于归因，不得通过停止线上控制器提高吞吐。

诊断模式下，`--seconds` 为 1–30 时，在读节点全部上线后还会加入一档 96 并发主路径对照 `primary.primaryWithReaders96`。期间持续巡检，健康成员变化立即报错。将该档与两个 `dedicatedClient96` 分别比较，可以区分复制和巡检的合计影响与实际分流的影响。查看 `requestLatency` 里商品、个人订单和购买的分位数，避免平均值掩盖购买延迟。容器 CPU 秒数 `componentCpuSeconds` 来自 cgroup v2，只统计前后都能识别到的相同容器 ID。节点用量与这些容器的差额也包含控制面、系统和采样时差。[实测与边界](../audits/v3-control-keda-compose.md)。

对照主路径连接池时，在下方 `v3_compare.py` 命令加 `--pool-control`。该开关只接受隔离模式。在两个分流窗口之间使用单独数据表，将一次性环境的主路径池临时设为 8，记录 `split.previousPool96`，恢复安装值后核对两台读副本身份并复跑。观察各档的 `writerPool`、成功 RPS 及三类请求 P95。只按相同巡检方式比较池大小，另列 CLI 巡检结果。

### P5 连续阶梯压测

在仓库根目录执行。从独立发压节点先用只读 GET 确认原入口能读到新表，再跑 12、48、96 并发各客户端 20 次的短测，按相同顺序分别测主路径和分流路径。预检不计入负载，实测请求不重试。短测使用独立数据表，逐档核账并记录资源。每档 1 至 3,600 秒，两个路径使用相同的窗口和独立同源表。示例的计时窗口共 18 分钟，另需准备镜像、导入数据、预热、核账和排空时间。

```sh
umask 077
run_dir="$(mktemp -d)"
python3 -IBu scripts/k3s/v3_compare.py --steady-seconds 60 120 360 \
  --local-reads --bind-images --readers 2 --output "$run_dir/steady.json"
```

* 默认使用临时 Docker 集群。只放行三张商品表。按默认读策略预热，停止压力后验证回主、追平、排空和双备。长测与短窗口的 `--isolate`、`--diagnose`、`--dedicated-only`、`--seconds` 分开执行。
* 短测与稳态每轮写出一行 `steady.orders.jsonl`，含表、轮号、客户端、序号、订单 UUID 和结果，档末另写摘要。短测表前缀为 `p5_burst_`，单列在 `burst`，不参与稳态吞吐对比。计时窗口内完成的成功请求用于 RPS，P95 和 P99 按整档计算。收尾请求仍参与 50/30/20 比例、客户、价格、库存及数据库摘要核对。失败、缺轮、重复订单或库存差异均阻断放行。流水保存在实验机，输出路径必须为新文件。为流水、临时排序库、主备数据和 WAL 预留磁盘。
* 压测失败时进程仍以非零状态退出。指定的 JSON 报告中 `status=failed`，`completed` 列出已通过核账的档，`current` 记录出错档、阶段、可用的请求摘要、资源及数据库观测。若发压端提前退出且没有摘要，`partialLedger` 只统计完整流水中的请求、失败与超时，不推算延迟、成本或核账结论。预热、撤流、排空等档外错误可能没有当前档。失败报告没有 `capacity`，不能用于放行。
* 普通短测和稳态在发压前用只读 GET 确认表可读。失败档如有完整流水，`current.settlement` 给出原主库的只读核账结果。`acknowledged` 为已确认订单数，`unconfirmedCommitted` 为无有效回执但已入库数，`unconfirmedAbsentAtCheck` 为检查时未查到数。`committedById` 仅列未确认订单 UUID 与当次查账结果。按批查询后再对全档订单、商品库存和历史数量做一致性校验。流水截断、数据库不可读、内容不符时均不得按未入库处理。`verified` 仅表示核账一致，压测仍失败。禁止据此重发。可在仓库根目录运行 `(cd scripts/k3s && SBI_V3_TIMEOUT_SMOKE=1 python3 -Bu -m unittest test_v3_capacity.Capacity.test_k3s_lost_commit_response_and_unsent_order)` 复现两种超时。
* `readerHits` 按实际 HTTP 响应头统计各只读副本的商品请求，合计必须等于 `sources.replica`。暂停回放时另核对商品标记、回主来源、恢复后全部健康副本回流与最终排空。
* 本地 `--readers 3`、`--readers 4` 和 `--readers 5` 均逐台暂停回放，每次写入新标记并核对其余各台的真实响应。恢复后必须命中全部副本，再测全组回主。逐台证据见 `replay.individual`。自有多机的 `--target-lab` 不执行故障注入。
* 低并发对照可执行 `python3 -IBu scripts/k3s/v3_compare.py --steady-seconds 12 8 8 --local-reads --bind-images --reader-steps --readers 3 --output "$run_dir/three.json"`，再改为 4 和新输出文件。仅限本地，12 并发窗口为 1–15 秒。各中间副本数使用同源独立表，核对窗口前后的复制连接和每台命中。结果在 `intermediate`。该诊断组冷却 30 秒，另列于默认 60 秒策略之外。巡检发布通过固定代理镜像的 BusyBox wget 从标准输入向本 Pod 回环地址发送，禁用环境代理，保留原有租约和撤流检查。
* `capacity.comparisons` 按并发列出吞吐变化、商品读实际分流占比、商品和下单 P95/P99 差值及每千次成功请求的成本系数。延迟差值为分流减主路径，负值表示改善。已知全套环境每小时费用时传 `--hourly-cost`，使用同一种货币。每千次费用等于小时费乘以窗口秒数再乘 1,000，除以 3,600 和窗口成功数。未知单价保持空值，系数不代表实际账单。基准、接管和恢复窗口分别报告。

#### 自有多机的隔离项目

首次按 [V3 §5](../supabase-v3.md#5-真机验收顺序) 从一台只读节点开始。需要对照多副本时，可在独立的新项目套用[三读节点 P5 样例](../examples/v3-elastic-p5.json)，替换节点名、域名和 S3 文件目录。它仅将 `readerNodes` 上限设为三台，保留默认读阈值。读节点从零按需启动。用五台对照时，在另一个同规格空环境将 `readerNodes` 增至五台，保持数据、负载、阈值和时间窗口相同。不要改写已有账本。分别核对吞吐、商品及下单 P95/P99，若下单退化则保留原配置。参见[本机对照与适用边界](../audits/v3-p5-capacity.md)。

此入口会在**一次性空项目**里建表、持续下单、滚动重启 REST 并创建发压 Pod。只在完成 §5 开测前检查的专用集群使用。禁用购机与其他自动变更，先验基线备份。命名空间必须是 `lab`，项目名必须是 `shop`。标准 elastic 或从 single 演进完成的同规格项目使用默认读阈值，仅将 `p5b_12_products`、`p5b_48_products`、`p5b_96_products` 放入白名单。等待唯一 watch 工作且读副本已排空。额外准备一台可信、独立的发压节点，预载同版 Storage 镜像。管理机须能访问原账本、节点统计、数据库磁盘计数和项目内的 Prometheus。

在管理机创建私有的 `lab.json`，用实际值替换占位项。磁盘填主库数据盘在主库容器 `/proc/diskstats` 中的设备名，避免同时统计整盘和分区。

```json
{
  "kubeconfig": "/absolute/path/to/lab.kubeconfig",
  "state": "/var/lib/sbi/v3/shop",
  "cluster": "<kube-system UID>",
  "operation": "<安装操作号>",
  "meter": "<独立发压节点名称>",
  "meterUID": "<发压节点 UID>",
  "writerDisk": "nvme0n1"
}
```

先单独预检。它检查账本与项目归属、节点 UID 和 Ready 状态、空项目、watch 时效、读副本排空、路由版本与白名单、数据库和 Prometheus 指标、节点与磁盘计数。只使用查询和容器内只读命令，不发布路由租约、不创建 Pod、不建表、不重启 REST。退出码为 0 且输出 `loadStarted: false` 表示预检通过。节点 UID 不足以证明物理隔离，仍需按 §5 核实机器、存储和基线备份。

```sh
python3 -IBu scripts/k3s/v3_compare.py --target-lab /absolute/path/to/lab.json --check-only
```

确认预检通过且环境可供独占后，再执行下面的压测。压测会重新执行预检。

```sh
python3 -IBu scripts/k3s/v3_compare.py --target-lab /absolute/path/to/lab.json \
  --steady-seconds 60 120 360 --output "$run_dir/owned.json"
```

多机模式只读取已有 watch 的状态，不启动第二个控制器，也不自动暂停真实副本回放。另按 §5 验证故障。节点 CPU 来自 kubelet，磁盘等待来自所选写库设备，缺失的容器级统计或限流周期不按零计。

发压 Pod 有运行时限。工具按创建时的 UID 请求删除，最多等待 90 秒并复查名称已释放，再写入 `loadPodRemoved: true`。删除失败、超时或同名替换均阻止成功报告，已完成窗口保留在失败报告中，查看 `cleanup` 字段。不要按名称强删同名 Pod。合成数据保留供核账，最后按实验清单核对并回收一次性项目。避免对同一库重复装载。

### 持续交易接管、独立重建与巡检开销

只在一次性 Docker 实验机执行。以下命令新建独立的内部网络和特权 K3s 节点，不使用主机 kubeconfig 或真实项目。需要本地已有上述 K3s 和业务镜像、MinIO、node:24-alpine 与 python:3.13-slim。指定 `--bind-images` 时 TMPDIR 必须已共享给 Docker。每次创建新的结果目录。

```sh
umask 077
run_dir="$(mktemp -d)"
python3 -IBu scripts/k3s/v3_order_drill.py --bind-images --output "$run_dir/ha.json"
go build -mod=readonly -o "$run_dir/manager" ./apps/manager/cmd/manager
SBI_JOINT_MANAGER="$run_dir/manager" python3 -IBu scripts/k3s/v3_site_smoke.py --bind-images --output "$run_dir/site.json"
python3 -IBu scripts/k3s/v3_compare.py --local-reads --isolate --seconds 30 --readers 2 --bind-images --output "$run_dir/commerce.json"
```

- 先单独断开两台备库的复制链路，保留 `.standbys.jsonl`。检查新订单在同步等待期间没有提前确认，恢复后按订单号逐笔查明超时结果，核对库存和双备摘要。`standbyLoss` 中的超时统计仅含在完全断开窗口内发起且在重连前超时的订单。
- 持续下单覆盖停库和业务网隔离。默认跑两轮，可加 `--rounds 4` 或 `--rounds 6` 在同一集群交替复测。保留每轮 `.jsonl` 流水，按请求序号关联发起、RPC 确认、读回及最终入库状态。按订单号查询不确定结果，禁止直接重发。逐轮核对 `commitReadback` 小于 20 秒和双备摘要。单独记录 `twoStandbys`。新装标准 V3 HA 的 REST Pod 在替代实例通过就绪探针并持续就绪 1 秒后允许旧实例退出，原有账本保留 5 秒。
- `window` 覆盖整轮，`faultWindow` 仅统计注入至双备恢复间完成的请求，分位数按成功请求计算。`resources` 记录节点 CPU、内存、写盘、共享盘平均等待、WAL 插入位置前进量、复制差距与连接池采样峰值。前后采样有少量额外时间，见 `sampleLeadSeconds` 和 `sampleTailSeconds`。跨时间线的 WAL 位置差可能含段间空隙。旧主和新主 PgBouncer 的累计等待分开列出，不能相减。未取得小时单价时只列成本系数。接管超时照常落盘并返回失败。分别查看 `transactionChecks` 与 `takeoverTimeTarget`。核账通过只说明交易检查达标，须单列未达到时间目标的轮次。
- 异地演练需要 Go、OpenSSL 和本机回环端口。用两个先后运行的 single 集群和独立 MinIO，分别保管三把临时密钥。源站撤流销毁后复制加密归档，清除源暂存区，再恢复隔离 Manager，核验物理全备、独立 WAL、函数、对象、原会话及 Realtime。只对演练创建的空目标补回全备后的一笔合成订单，验证同一回环 HTTPS 入口读写，最后从新站备份再次恢复核账。脚本清理临时数据。正常 PITR 仍限定在原集群的临时只读库。计时起点、适用范围见[独立目标复验](../audits/v3-continuity-recovery-performance.md)。
- 读巡检在标准 Linux K3s 本机配置上复用到回环 API 的 TLS 连接，每次重新读取清单。其他配置、变更和 SQL 执行继续走 kubectl。`--local-reads` 在实验中用独立 Python 进程连接 K3s server 的回环地址，`--isolate` 另插入相同流量的 CLI 分流对照。核对商品命中、订单 P95、超时、暂停回放回主、追平、排空和同步流。[本地记录和限制](../audits/v3-continuity-recovery-performance.md)。

### 独立 KEDA 业务指标演练

使用单独的临时 K3s 网络和数据库，与项目自带的指标适配器演练分开运行。先在本机缓存 `p8_upgrade.py` 的 K3s、数据库、业务和监控镜像，以及 `keda.py` 固定的三个镜像。提供原始 KEDA 2.19.0 发布清单，由程序核验 SHA-256。实验需要本机 Docker 的特权 K3s 容器，使用保留名称 `p8up-k3s`、`p8up-pg` 和 `p8up-net`。

```sh
python3 -IB scripts/k3s/p8_upgrade.py --pressure --keda-manifest /tmp/keda-2.19.0.yaml --report /tmp/keda-pressure.json
```

Docker Desktop 若导出不完整的多架构缓存，按 [P8 升级演练](p8-upgrade.md)另传 `--keda-archive /absolute/path/to/verified-keda.tar`，使用已独立核验的原生平台离线包。

只对实验 REST 和 Functions 启用策略。阈值为每副本 2 RPS，稳定期 30 秒，范围 1–2。记录初始、施压、停压后的有效外部指标，检查两个 HPA 对应的 ScaledObject 归属、就绪副本和代理后端请求计数。核对 REST 数据与函数版本，撤销后复查直连。缺失指标不计作零，检查报告的 `status` 和 `cleanup`。本演练不申请云主机。

### 单机恢复、CPU 弹性和演进复测

```sh
python3 -IB scripts/k3s/v3_hpa_smoke.py
python3 -IB scripts/k3s/v3_evolve_smoke.py --routine
```

首条在一个临时节点复验重复安装、WAL 续归档和只读 PITR，再通过项目预览与确认路径配置 CPU HPA。使用实验目标 30%、1 至 2 副本，向 REST 与 Functions 健康端点施压，按就绪端点 UID 对照接收字节变化。保留 300 秒缩容稳定窗口，结束后核对策略撤销。可选 --evolve 在撤销 HPA 后继续常规演进。此项不验证业务指标、KEDA、云端采购或真实用户流量比例。第二条验证演进中的撤销、提交后续跑、双备订单和读路由，不执行停主库步骤。迁移提交及撤销需要连续三次 Realtime 租户健康响应，失败重新计数。重试只涉及健康查询。
