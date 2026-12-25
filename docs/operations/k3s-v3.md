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

### 2026-12-17 本地演练记录

两套环境并行运行，每套为一个应用兼 K3s 控制节点、三个数据节点和独立 MinIO。每个 K3s 容器上限 2 CPU、4 GiB，所有容器共享一台 Docker Desktop。控制循环调用生产 reconcile，测试轮询间隔 0.5 秒，当时的 watch 稳态轮询间隔 3 秒。结果包含调度和探测开销，不能用于承诺生产 RTO。

| 故障注入 | 进入隔离阶段 | 进入升主阶段 | 原入口完成新写入和读回 | 控制器回到监视阶段 |
|---|---:|---:|---:|---:|
| 主库节点 eth0 分区，带外通道可用 | 14.31 s | 19.53 s | 53.39 s | 96.39 s |
| 主库 Deployment 缩至零 | 5.81 s | 39.59 s | 82.46 s | 74.89 s |

所有时间从故障注入开始。回到监视阶段表示数据库已恢复一主两备。应用层另行核对 SQL 和 REST 新写入，故两项可能先后不同。每轮核对故障前 100 笔订单、接管后的 SQL 和 REST 各一笔、旧主回归后再写一笔。原 REST 返回完整有序的 103 条记录，两备只读且均回放至 103 条，原会话刷新、对象读取、Realtime 租户健康、Prometheus 数据均通过。另测两备同时失联时提交停在 SyncRep，恢复后才完成。未运行阿里云、整机断电、真实带外 SSH 或持续高并发测试。

## P2 · 弹性只读副本

新建 P1 项目时可为允许短暂陈旧的查询指定一至五台独立 K3s 工作节点。不要使用主备、应用或仲裁节点。每个节点需预载与主库相同版本的 PostgreSQL、PgBouncer 和 PostgREST，预留足够的本机临时磁盘容纳全库基备和 WAL。此模式调度已有节点上的数据库工作负载，不改变 ESS 期望容量。P2 由同一 watch 进程的独立线程和独立状态目录管理，不参与主库选举。

沿用上面 P1 的 Bash 数组和已核对的集群 UID。在第一次执行 plan 和 install 之前增加参数，例如

```bash
args+=(--reader-node read-a --reader-node read-b
       --read-policy '{"upRps":100,"downRps":20,"upSamples":2,"downSamples":5,"cooldown":60,"maxLagBytes":1048576}')
```

上例为默认阈值。每轮完成后等待 2 秒再采样，实际间隔还包括采集耗时。只统计独立只读入口接收的请求。连续两个样本达到每台 100 RPS 后增加一个副本，零副本时按一台计算。连续五个样本不高于缩容后每台 20 RPS 且无活动请求时排空一台，最少为零，变化后冷却 60 秒。请求计数器重置、采样缺失和冷却期不应累计触发次数。查看状态文件 `/var/lib/sbi/v3/shop/readers/checkpoint.json` 中的 rps、members 与 healthy。该文件与主库账本均需保持私有。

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
| [elastic](../examples/v3-elastic.json) | 5 到 9 | HA 加一至五个独立的弹性读节点，示例使用两个 |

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
