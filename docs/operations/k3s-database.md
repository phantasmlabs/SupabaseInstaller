# V2 P5 数据库弹性与接管

此入口默认关闭，适用于由同一个本地 Docker daemon 独占控制的 PostgreSQL 16 三节点池。应用可经 HAProxy 访问读写入口。它没有接管现有 Compose、Patroni 或 K3s StatefulSet。严禁将另一个控制器管理的数据库、数据卷或入口交给本控制器。跨主机继续使用原有 Patroni、见证和隔离流程。一个 Docker 宿主机无法承受整机损失。

## 一键复现

在仓库根目录、可用的本地 Docker 环境中执行以下命令。需要 Debian 版 postgres:16、带 socat 的 haproxy:3.0、Python 3.9+，以及可供 Docker 挂载的临时目录。

```bash
python3 -B scripts/ha-lab/k3s_db_pool.py
```

脚本创建随机命名的隔离网络，启动三台数据库和一台代理，不映射宿主端口。它在临时实例中创建订单、注入延迟、强停两任主库、恢复逻辑备份并核账。结束后移除本次创建的容器、匿名卷和网络。脚本中的测试账户和本地认证仅适用于隔离演练。

## 控制器配置

以下示例要求先按演练脚本的 setup 准备专用容器。将策略写入受管文件，状态父目录和代理配置目录应由管理进程独占写入。

```json
{
  "pool": "shopdb",
  "nodes": ["shopdb-a", "shopdb-b", "shopdb-c"],
  "proxy": "shopdb-proxy",
  "directory": "/var/lib/sbi/shopdb/proxy",
  "minStandbys": 1,
  "readConnections": 24,
  "maxLagBytes": 1048576,
  "failureWindows": 3
}
```

- 所有容器需要 sbi.database=shopdb 标签及唯一同名 DNS 记录，使用同一专用 IPv4 网络。三台数据库的 PID 1 为 sleep infinity，关闭容器自动重启，PGDATA=/var/lib/postgresql/data/pgdata，各用独立持久卷。A 初始为主库，B、C 初始为空。只支持默认表空间。三台需配置 replicator 复制权限、私有 .pgpass、可信本地 postgres 管理连接及足够的 WAL 保留空间。不要向业务或外部网络开放节点直连。
- init-proxy 先生成关闭所有后端的配置。再启动策略中的 HAProxy 容器，将 directory 只读挂载到 /usr/local/etc/haproxy，确保容器有目录遍历权限。使用默认镜像入口。管理套接字仅在代理内可用。
- tick 会实际变更集群，run 在前台持续调度，status 读取最近的持久化进度。配置、Docker ID 和状态目录须保持一致。不可复制账本、删除归属标记或并行启动多个控制器。

```bash
node=./scripts/install-supabase-node.sh
policy=/etc/sbi/shopdb.json
state=/var/lib/sbi/shopdb/state
"$node" k3s database init-proxy --policy "$policy"
# 在此启动绑定上述配置的代理容器
"$node" k3s database tick --policy "$policy" --state "$state"
"$node" k3s database status --state "$state"
"$node" k3s database run --policy "$policy" --state "$state" --interval 10
```

## 行为与边界

默认先从 A 基备出同步 B。B 上非 postgres 角色的客户端连接达到阈值时，自动用预置的第三个容器建立异步 C。连接统计包含空闲连接。minStandbys 设为 2 可提前建立两台备库。**只有两台备库均已纳管且同步采样有效才允许自动接管**。单同步备失联可能阻塞提交，不自动降低同步级别。禁止业务关闭同步提交、变更复制目标或放开其他复制客户端。

代理 5432 指向写主，5433 指向通过身份、时间线、复制状态和 WAL 回放差距检查的备库。未通过的节点会被摘除并断开对应会话，追平后恢复。没有可用备库时读入口回落主库，客户端仍须使用只读角色。需要写后立即可见的请求应走主库。连接预算按扣除保留连接后的一半分配，回落时主库读写平分预算。使用采样判断，无法保证每条查询时刻的延迟上限。

第一次主库探测失败先关流量。达到连续失败次数，核验第三台备库及指定同步候选，须确认旧主容器退出或数据库进程已停，再通过 Docker 确认旧主隔离。SQL 连接失败本身不足以强停运行中的主库。仅提升同一进程、已回放收到 WAL 的指定候选，并校验新时间线。先从新主重建同步备、恢复入口，再将旧主重建为只读备库。重建使用 pg_basebackup 和 pg_verifybackup，保留原目录于数据卷内 .sbi-replica.*/previous。预留旧数据、备份和新副本共存的空间，人工核对后再按保留策略处理。重建耗时受数据量制约。

blocked 时检查容器身份、代理状态、同步配置和备份空间。修复后保留原账本继续运行。整个过程依赖单一 Docker 管理权限、独占的控制进程和不可自行重启的旧主。禁止手动启动原主数据目录。实验结果不覆盖独立故障域、分区仲裁、真实 Supabase 全库恢复或持续写压下的恢复时间。
