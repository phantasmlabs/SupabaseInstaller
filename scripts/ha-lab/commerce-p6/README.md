# P6 商城压测客户端

沿用 [P4 商城对照](../../../docs/superpowers/specs/2026-12-16-docker-p4.md) 的 balanced 客户端及核账规则。这里包含客户端、初始数据、核账和离线汇总，不会启动数据库或创建凭据。

- 仅在隔离的可丢弃实例上使用。seed.sql 会清空两张业务表并创建测试用 auth.uid 和下单函数。需要显式传入 psql 参数 `-v sbi_commerce_lab=on`。每轮按原流程卸载 P3 和 P2，再重新装载初始数据、commerce-optimize.sql、cache-watch.sql、commerce-p2.sql 和 commerce-p3.sql。确认物理复制、事件监听和代理均已就绪。具体要求见[操作说明](../../../docs/operations/ha-read-cache.md)。
- 在 Linux 客户端工作目录准备权限受限的 sessions 文件，包含 1000 行用户 UUID 和 JWT，以空格分隔。UUID 为 PostgreSQL 表达式 `md5('sbi-'||i)::uuid` 的结果，i 取 0 至 999。每个 JWT 的 sub 与该行 UUID 一致，角色为 authenticated。仅使用测试签名密钥。
- 客户端需在私网解析 cache0、cache1、cache2 的 8081 端口。示例运行 `SPLIT=1 AFFINITY=on ./balanced3 384 15 0 New4V2E`。参数为并发、持续秒数、Unix 开始秒（0 立即开始）、轮次。请勿设置 DIRECT。依次运行 12×3、96×10、192×10、384×15、768×10、1536×10、12×6，每档输出一行到同一轮次的 .jsonl 文件。每档结束后将三个代理的本地 /metrics JSON 依次追加到 .m 文件。全轮结束后以 psql -XAt 和相同实验开关执行 audit.sql，保存 .audit 文件。不得将 sessions 或连接串放进报告。
- 文件名前缀用 Old 表示 P4，New 表示 P6，同一版本至少两轮。用 `python3 report.py 输出目录 轮次1 轮次2 轮次3 轮次4 --save 结果.json` 汇总。已存档的多版本数据须选择对应候选版本，避免把调参轮次混在一起。

从仓库根目录复算本次最终结果

```sh
python3 scripts/ha-lab/commerce-p6/report.py docs/superpowers/specs/2026-12-16-v2-p6.json --candidate New4V2E New4V2F
```

## 单主写入对照

使用同一版 P6 代理和相同连接、缓存、同步复制策略，仅切换商城订单 INSERT 触发器。仅在上述一次性商城实验库使用。P2 安装阶段给优化组额外传入 `-v p6_bulk=on`，基线不传。启用后先运行 commerce-p3-check.sql 和本目录 check-bulk.sql。后者验证多用户合并、重复用户、冲突、空语句、更新、删除、超限与监听健康检查，操作全部回滚。额外的安装、回退说明见[缓存操作文档](../../../docs/operations/ha-read-cache.md)。

每轮除既有 .jsonl、.m、.audit 外，额外采集三类数据。

1. 每档开始在 .time 写入一行并发数、空格、Unix 秒。
2. 在专用实验主库使用 psql -XAt 执行下列采样，输出到 .wait，随压测停止。每行统计此时活跃的写入连接数。running 表示没有可见的等待事件，不能等同 CPU 耗时。

```sql
SELECT extract(epoch from clock_timestamp())::bigint,coalesce(wait_event,'running'),count(*)
FROM pg_stat_activity WHERE usename='sbi_batch_writer' AND state='active'
GROUP BY wait_event;
\watch 0.05
```

3. 专用实验实例启用 pg_stat_statements.track=all，按轮隔离计数。在 .stat 保存以下 psql -XAt 输出。嵌套语句时间包含在外层计数中，不能相加。

```sql
SELECT calls,round(total_exec_time::numeric),round(mean_exec_time::numeric,3),wal_bytes,
       left(replace(query,chr(10),' '),70)
FROM pg_stat_statements
WHERE query LIKE 'SELECT status FROM sbi_readcache.buy_batch%'
   OR query LIKE 'INSERT INTO sbi_readcache.pending%'
   OR query LIKE 'SELECT sbi_readcache.collect%'
   OR query LIKE 'WITH requests AS MATERIALIZED %'
ORDER BY total_exec_time DESC;
```

以 `python3 -B writer.py 输出目录 Old4P6A New4P6A New4P6B Old4P6B --save 结果.json` 汇总。直接传入[已存档数据](../../../docs/superpowers/specs/2026-12-16-v2-p6-writer.json)可复算。每批耗时由代理计时，包含驱动、网络和提交。排队时间按订单计算，包含合批等待。等待占比按活跃连接样本加权，时间戳按秒划分，档位交界处有采样误差。

## 同步提交与 WAL 复测

使用 [writer.py 的采集方法](#单主写入对照)，额外采集 .wal、.b、.c 三个文件。文件名前缀 Old 和 New 的两组均启用 p6_bulk 与 P6 代理。Old 使用前次 P6 单主写入优化版，New 增加库存合并、繁忙时扩展合批窗口及显式零等待的商品读重试。各轮重建同一测试数据，保持数据库参数不变。正式档位、预热、恢复全部包含在每轮 WAL 用量内。

主库分别在开始和结束时以 psql -XAt 执行一次下列查询，保存两行至 .wal。WAL 插入位置差包括后台进程产生的日志。按本轮成功订单数归一，不能解释为单条 INSERT 的精确成本。wal_sync 和 wal_write 为数据库累计计数，可能存在统计刷新延迟。

```sql
SELECT pg_current_wal_insert_lsn()-'0/0'::pg_lsn,wal_sync,wal_write,wal_fpi,
       current_setting('synchronous_commit'),current_setting('fsync'),
       current_setting('full_page_writes'),current_setting('synchronous_standby_names')
FROM pg_stat_wal;
```

在 B 和 C 以 psql -XAt 分别采样至 .b 和 .c。读保护还检查时间戳、连接身份、接收状态和是否暂停。超出 256 KiB 的采样数是风险信号，无法映射到某个具体失败请求。

```sql
SELECT extract(epoch FROM clock_timestamp())::bigint,
       pg_wal_lsn_diff(greatest(latest_end_lsn,flushed_lsn),pg_last_wal_replay_lsn()),
       status,pg_get_wal_replay_pause_state(),extract(epoch FROM clock_timestamp()-last_msg_receipt_time)
FROM pg_stat_wal_receiver;
\watch 0.05
```

用 `python3 -B wal.py 输出目录 Old4WalA New4WalB New4WalC Old4WalB --save 结果.json` 做校验和汇总。用 `python3 -B wal.py ../../../docs/superpowers/specs/2026-12-16-v2-p6-wal.json` 复算。单独测试库存队列的中间轮次不计入最终均值。SyncRep 以每千笔订单中采到的活跃等待连接数衡量。采样间隔和并发会影响该指标，它并非用户请求的等待毫秒数。

本次追加了第三组以检查异常波动。完整原始采集顺序为 `Old4WalA New4WalA New4WalB New4WalC Old4WalB Old4WalC New4WalD`。New4WalA 仅包含库存 SQL，wal.py 保存该轮但从两组比较中排除。两张表分别以各轮吞吐、延迟、下单速率的中位数和算术平均值比较，失败率均按原始请求数汇总。

## 双主分片对照

仅限已准备好的隔离、可销毁 P6 商城实验环境。分片切换会清空数据、重建种子订单号。不能用它直接迁移已有项目，也不能将两份完整库存各自开放写入。

1. 基线沿用上面的 P6 WAL 版，开启 p6_bulk、p6_stock 和 CACHE_P6。实验工作目录需有内部网络 sbi-ab16 的 a/b/c 集群、调用 pg-ab16-节点名 内 psql 的 ./sql 包装器、read_guard.sql、三个节点的 TLS 目录 a/b/c（证书另有 writer-a/b/c 别名）、batch-url、p1sec/database-url 和 CA。以仓库中本目录的绝对路径作为 LAB。运行 bash "$LAB/shard-db.sh"，再运行 SBI_COMMERCE_LAB=on python3 "$LAB/shard-connections.py"。脚本依赖首组的本地测试凭据格式，不开放主机端口。私有文件只挂载给对应的测试容器。
2. 为第二组复制私网 PostgREST 与网关配置。writer-b 是写端，writer-c、writer-a 只读。读端同样启用 sbi_read_guard.require_fresh_replica，使用独立服务名和解析目标。每轮先停代理并清理专用缓存，分别在 a 和 d 执行卸载 P3、P2、分片约束（shard-seed.sql 传 uninstall=on，仅已分片时），移除缓存触发器，再执行 seed.sql、commerce-optimize.sql、shard-seed.sql、cache-watch.sql、commerce-p2.sql、commerce-p3.sql、shard-check.sql。分片 SQL 均需传 -v sbi_commerce_lab=on 和 -v shard=0（a）或 1（d）。shard-check.sql 仅执行回滚测试。
3. 三个代理均保留原 CACHE_* 配置，额外设置 CACHE_SHARDS=2，CACHE_PRIMARY 指向第一组写端 PostgREST 根地址。第二组使用 CACHE_SECOND_ORIGIN、CACHE_SECOND_READ_POOL（同一网关地址）、CACHE_SECOND_PRIMARY（第二组写端 PostgREST 根地址）、CACHE_SECOND_DATABASE_FILE、CACHE_SECOND_BATCH_FILE、CACHE_SECOND_ORDER_REPLICAS_FILE。后三者依次指向挂载的 db2、batch2、order2。两个 primary 必须是与各分片对应的私网 HTTP 地址。每个分片使用独立缓存命名空间和失效监听。该监听端口只支持文中三种商城请求，订单 GET 和商品 GET 均要求显式 eventual。写入必须将 UUID 最低位设为 SKU % 2。关闭分片时应将流量切回相应的完整数据集，不能在拆分后只关闭代理开关。
4. 双分片客户端额外传 SHARD_UUID=on，其他负载参数不变。沿用 .jsonl 和 .m，另将各档三个代理的 /metrics/1 存为 .m2。两主库分别以 psql -XAtq 执行 shard-audit.sql，记录为 .a.audit 与 .d.audit。单主只保存 audit.sql 的 .a.audit。以 python3 -B shards.py 工作目录 报告.json OldA OldB OldC NewB NewC NewD 核账。复算时仅传报告文件。
5. 负载停止后，将 probe 子目录编译成与 Docker 客户端架构匹配的 Linux 程序，放入 ab16-client:/tmp/probe。确保只有本次测试会访问实验集群。依次运行 SBI_COMMERCE_LAB=on bash "$LAB/shard-sync.sh" 和 SBI_COMMERCE_LAB=on bash "$LAB/shard-read.sh"。前者写入额外订单并分别暂停 b 和 e，后者暂停 b/c/e/f 的回放并检查回退后恢复。故障演练必须在压测核账之后执行。

## 双分片 P0 三组对照

沿用双主实验的私有网络与服务名。数据库六个实例均配置 max_wal_size=128MB、min_wal_size=32MB。两个主库分别需要 FIRST 1 (b) 与 FIRST 1 (e)。第二组连接文件默认仅创建者可读，需要将其以对应容器 UID 可读的权限挂载到只读私密目录。实验进程 UID 为 10001。

- 单主组 OldA、OldB、OldC 使用原有单主 P6 配置。
- 原双分片组 NewA、NewB、NewC 使用 CACHE_SHARDS=2。不开启 CACHE_SHARD_P0。
- 优化组 NewPA、NewPB、NewPC 额外指定 CACHE_SHARD_P0=on。在 cache0、cache1、cache2 分别指定 CACHE_SEAT=0、1、2，均需解析内部 cache0:8081 和 cache1:8081。每个分片由一个指定入口合批，其他入口使用原始凭据转发请求。只在隔离可信的 Docker 内网使用本实验的 HTTP 转发。外部不应访问内部转发路径。切换前清空在途请求并一起重启全部代理，关闭该开关即可回退至原双分片。无需更改 DB 结构。两版双分片均启用客户端 SHARD_UUID=on。
- 在各组每档结束保存原有采样，另将客户端容器 /proc/meminfo 中的 MemAvailable 和 SwapFree 追加到 轮次.mem。完成单主三轮后，按 NewA、NewPA、NewB、NewPB、NewC、NewPC 顺序交替运行。每轮重新构建数据，保留失败请求。执行 python3 -B p0.py 输出目录 --save 报告.json。复算只需执行 python3 -B p0.py 报告.json。
- 核账之后用当前 probe 整个包构建 /tmp/probe。单独运行 SBI_COMMERCE_LAB=on bash "$LAB/shard-duplicate.sh"。脚本在两个分片各创建一个新订单，同时从三个入口提交相同的订单号，检查同一用户最近订单、其他用户隔离、六个实例的订单数和库存扣减。只在专用空闲环境运行，且不要和压力负载、暂停备库等测试重叠。
