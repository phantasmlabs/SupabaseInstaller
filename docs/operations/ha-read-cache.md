# HA 公共表读缓存

> 历史记录。原生 HA 实验、离线迁移和区域恢复工具已退出主线，以下旧命令不适用于当前发行包。当前操作见 [V3 手册](k3s-v3.md)。

缓存默认关闭。仅允许显式指定一张 `public` 表。开启前确认所有通过验证的 `authenticated` 用户都能看到相同的行、列和表示，且业务允许短暂读到旧数据。不要选择订单、用户资料、按租户过滤的数据、依赖用户身份的视图或需要额外授权钩子的表。不要通过关闭 RLS 满足启用条件。

现有私网访问路径保留 HA Edge 的准入和摘流控制。以 A 席为例，HA Edge 将符合条件的读取交给 `read-cache-a:8081`，代理回源到 `managed-gateway-a:8080`。B、C 席使用各自的别名。外部入口继续指向 HA Edge。缓存端口和 Envoy 端口都不能向公网发布。如果无法建立到本席缓存的连接，HA Edge 将同一 GET 交给本席 Envoy。请求已发出后超时或收到 HTTP 错误时不自动重放。停止服务前先按以下步骤移除缓存路由。

## 1. 安装事务失效队列

在目标主库的 `postgres` 库中使用已有的超级用户连接。先审阅[安装脚本](../../scripts/ha-lab/cache-watch.sql)。它需要在目标表添加两个触发器，在本库创建队列表和 DDL 事件触发器，并使用一个集群级内部角色。以下示例只针对已明确允许共享的实验商品表。

准备一个项目专用的低权限登录账号。若账号已存在，先核对权限和用途。以下命令供首次创建时使用，在受信任的交互式 `psql` 会话中执行，使用密码提示输入凭据。

```sql
CREATE ROLE sbi_cache_watcher LOGIN NOINHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS;
GRANT CONNECT ON DATABASE postgres TO sbi_cache_watcher;
\password sbi_cache_watcher
```

此账号只需连接目标库，监听通知并调用资格和消费函数。不要授予业务表、队列表或内部角色的读写权限。安装时的 `listener` 必须是已存在的登录角色。脚本默认选择 `sbi_cache_watcher`，直接授予其 `sbi_readcache` 的使用权及 `eligible(text)`、`flush(text)` 两个函数的执行权。若更换账号，应从旧账号撤销这些权限。内部角色 `sbi_cache_queue` 由脚本创建，禁止登录，持有队列函数及其执行所需的队列表权限。不得将其授予其他账号。

```sh
psql -X -d postgres -v relation=sbi_products -v mutable=stock -v listener=sbi_cache_watcher -f scripts/ha-lab/cache-watch.sql
psql -X -d postgres -Atc "SELECT sbi_readcache.eligible('sbi_products')"
```

第二行应返回 `t`。目标必须是普通表、单个整数主键 `id`、无 RLS 且允许 `authenticated` 读取。表名和可变列名限小写字母、数字和下划线，不以数字开头。禁止将排序或筛选列 `id`、`category` 设为 `mutable`。仅修改指定列（这里是 `stock`）且主键为未改变的正整数时，目标为单个商品 ID。其他字段改变、插入、删除和截断使整表失效。

业务事务只写入 `sbi_readcache.dirty`，回滚不产生失效记录。每表有 65,536 个桶，同一 ID 重复写入同一桶，不同 ID 冲突时保守地标记整表。行数有上限，仍需为日志、复制、死亡元组和自动清理预留空间。停掉缓存但保留触发器时，业务写入仍有队列开销。

每席预留一条直连可写数据库的专用连接，不能使用事务级连接池承载 LISTEN。各连接约每 20 毫秒尝试一次批量消费，以 `SKIP LOCKED` 协作，删除和广播在同一事务内提交。通知仅含已变化的正整数 ID 或整表标记，不含行内容。每批超过 256 个桶时整表失效。单批达到 2,048 个桶或最早取出的记录超过 1 秒时，广播重连信号，暂停使用缓存并重新检查。数据库断连、消费失败、资格丢失或收到本库 DDL 事件时，代理停用缓存并清空本地条目，直至重连验证通过。资格约每秒复核，通知和复制都有延迟。

可在有权限的维护连接上观察队列。持续增长时检查各席 `ready`、监听账号授权、主库连接与锁等待。正常情况下由代理调用消费函数，不需要人工清空队列。

```sql
SELECT relation, count(*) AS dirty_buckets, clock_timestamp() - min(queued_at) AS oldest
FROM sbi_readcache.dirty GROUP BY relation;
```

## 2. 准备 Redis 和凭据

各席使用同一项目专用的 Redis 和一致的 JWT 签名配置，并保持主机时钟同步。跨席缓存页的时间戳要与本地收到的失效通知比较。Redis 必须能从 `sbi-ha-$HA_EDGE_SERVER` 私网访问。可使用私网 Redis 7.4 实例或在该网络上单独运行 `redis:7.4-alpine`，配置访问控制、内存上限和淘汰策略。不要为此给项目网络增加公网出口。跨主机优先使用受信 CA 签发证书的 `rediss://`。Redis 数据可被重建，仍需按业务数据保护，禁止不可信服务写入。

在每台 Docker 宿主机建立专用绝对路径目录，例如 `/etc/sbi/read-cache/$HA_EDGE_SERVER`。仅放以下文件，使用本机凭据管理工具写入，禁止提交到仓库。保持目录私有，容器以 UID/GID 10001 运行，密钥文件可用 `root:10001` 和 `0440`。脚本逐个只读挂载文件，拒绝符号链接。

| 文件 | 内容 |
|---|---|
| `redis-url` | 含凭据的 Redis URL。使用 URL 编码的用户名和密码。 |
| `database-url` | 专用监听账号的 pgx DSN。需能连接可写的 `postgres` 库并调用 `sbi_readcache.eligible(text)` 和 `sbi_readcache.flush(text)`。 |
| `jwt-secret` | 项目当前的 HS256 签名密钥原文，至少 32 字节。请勿放入用户访问令牌。 |
| `pg-ca.crt` | 使用私有 CA 时提供 PEM 根证书，容器路径为 `/run/cache/pg-ca.crt`。 |

数据库 DSN 可采用以下形式，替换账号、密码和与证书匹配的实际主机名。已启用 `WriterAccess` 的新建受管数据库会为固定角色 `sbi_cache_watcher` 提供 HBA 规则。已有实例需先更新节点配置，逐席位摘流并按 HA 更新流程重建数据库运行容器，保留数据卷。确认所有可能升主的节点已加载新规则，再切换缓存流量。未启用 `WriterAccess` 或自定义账号的部署需另行配置 HBA。安装 SQL 不会创建监听账号或修改 HBA。网络规则应仅允许缓存所在私网通过 TLS 和 SCRAM 连接该账号的 `postgres` 库。使用实际监听账号验证 `SELECT sbi_readcache.eligible('sbi_products'), has_function_privilege(current_user, 'sbi_readcache.flush(text)', 'EXECUTE');` 两项均为真。

```text
host=pg-a,pg-b,pg-c port=5432 dbname=postgres user=sbi_cache_watcher password=WATCH_PASSWORD sslmode=verify-full sslrootcert=/run/cache/pg-ca.crt target_session_attrs=read-write
```

## 3. 部署并切流

在仓库根目录构建镜像，向每个应用席位分发相同版本。将 `HA_EDGE_SERVER` 设为部署的 32 位小写十六进制服务器 ID。以下命令在 A 席执行，其余节点分别使用 `--seat b` 和 `--seat c`。

```sh
docker build -f deploy/ha-read-cache.Dockerfile -t sbi-ha-read-cache:1 .
scripts/install-ha-read-cache.sh start --server-id "$HA_EDGE_SERVER" --seat a \
  --relation sbi_products --secrets-dir "/etc/sbi/read-cache/$HA_EDGE_SERVER" --ttl 2s
```

TTL 取 1 至 30 秒的整数，默认 2 秒。Redis URL 必填，运行时 Redis 断连会暂时跳过二级缓存。当项目约束签发方或受众时，设置匹配的 `--issuer` 和 `--audience`。命名空间取自服务器 ID，各席配置必须一致。启动失败时不要切流。先用以下命令检查容器，再按需执行停止命令。已存在同名容器时脚本不会替换它。

```sh
docker exec "sbi-ha-$HA_EDGE_SERVER-read-cache-a" wget -qO- http://127.0.0.1:9902/healthz
docker exec "sbi-ha-$HA_EDGE_SERVER-read-cache-a" wget -qO- http://127.0.0.1:9902/metrics
```

所有目标席位就绪后，在原有 HA Edge 的 Compose 环境加入 `HA_EDGE_CACHE_RELATION=sbi_products`。复用原部署的 Compose 项目名、环境及所有覆盖文件，重建并依次切换 `ha-edge` 和已配置的 `ha-edge-second`。每次先摘流一处，确认恢复就绪后再切下一处。单入口需要维护窗口。检查[原有入口和摘流流程](ha-preflight.md)。

使用现有私网客户端，携带有效的 HS256 Bearer JWT 和 `X-SBI-Read-Consistency: eventual`，重复请求同一个分页，再比对各席的指标。

```http
GET /rest/v1/sbi_products?category=eq.42&order=id&limit=12&offset=0 HTTP/1.1
```

匹配范围限于普通 JSON GET、分类等值查询、按 ID 排序和明确的分页参数。每页 1 至 100 行，偏移量 0 至 1,000,000，响应页最多 64 KiB。请求头采用允许列表，额外的 Cookie、Range、Prefer 或 API key 等会绕过缓存。不要为了提高命中率而删除上游要求的凭据。遗漏一致性头、RPC、写入、其他表或附带改变表示的选项均不共享响应。订单确认和权限变更后的查询应省略 eventual。缓存过期和批量失效通知都不能保证写后立即可见，尤其在备库回放滞后时。逐席验证修改商品、提交后重新读取、回滚事务、订阅断连和拒绝无效凭据。

检查各席 `/metrics`。应看到 `ready=true`。观察两次采样之间的增量，验证重复请求后 `l1`（本席命中）、`l2`（Redis 命中）或 `merged`（同席合并）增长。对照 `origin`（缓存未命中而回源）、`bypass`（直通）、`invalidations`（收到失效通知）和 `redis_errors`（Redis 故障）。这些计数只覆盖进入缓存代理的流量，不能据此推算整个 API 的命中率。健康检查通过后仍需实际验证命中和失效。

## 4. 回退与清理

从两个入口的环境中移除 `HA_EDGE_CACHE_RELATION`，按原顺序重建入口。确认已恢复经同席 Envoy 的原路径，待在途请求结束后，在各席执行对应的停止命令。

```sh
scripts/install-ha-read-cache.sh stop --server-id "$HA_EDGE_SERVER" --seat a
```

该命令停止并移除与服务器、席位和标签匹配的缓存容器。不会删除 Redis、密钥文件、网络和数据库对象。变更 JWT 密钥、表结构或授权前也应先回退路由，重新审查资格和凭据并重建缓存容器后再启用。

彻底撤销时，先确认该表已无缓存流量，在原库删除该表的触发器和残留队列项。仅停止代理会留下触发器。

```sql
BEGIN;
DROP TRIGGER sbi_cache_update ON public.sbi_products;
DROP TRIGGER sbi_cache_reset ON public.sbi_products;
DELETE FROM sbi_readcache.dirty WHERE relation = 'sbi_products';
COMMIT;
```

确认本库已无其他表使用缓存后，再删除共享对象。以下事务不使用 `CASCADE`，意外依赖应先排查。

```sql
BEGIN;
DROP EVENT TRIGGER sbi_readcache_ddl;
DROP FUNCTION sbi_readcache.flush(text), sbi_readcache.eligible(text),
              sbi_readcache.ddl_changed(), sbi_readcache.changed();
DROP TABLE sbi_readcache.dirty;
DROP SCHEMA sbi_readcache;
COMMIT;
```

最后清理本次额外配置的 HBA 条目、监听凭据和数据库连接授权。受管 HBA 中的固定规则不授予账号登录资格，无需手工修改受管文件。只有在所有库都已停用且确认两个角色由本次部署专用时，才执行以下示例。使用自定义监听账号时按实际名称和权限清理。

```sql
REVOKE CONNECT ON DATABASE postgres FROM sbi_cache_watcher;
DROP ROLE sbi_cache_watcher;
DROP ROLE sbi_cache_queue;
```

## P2 商城实验模式

仅用于本文压测的固定商城模型。该模式会替换下单函数、商品触发器并给订单增加触发器，禁止在任意同名生产表上直接运行。要求 `sbi_products` 所有已认证用户可见内容相同，仅含扁平标量，`stock` 为非负整数。要求 `sbi_orders` 已开启 RLS 且只按已认证用户 UUID 过滤，使用相同 HS256 签名、受众、发行者和令牌有效期约束。依赖动态授权、会话撤销钩子或其他行列策略时不要启用。公共表模式的共享范围不变。

1. 先安装上文的缓存 SQL、专用监听账号并准备独立 Redis。暂停实验流量，按原配置保存已有 RPC 和触发器定义。使用实验库管理员运行以下两条命令。
   ```sh
   psql -X -U supabase_admin -d postgres -v sbi_commerce_lab=on -v listener=sbi_cache_watcher -f scripts/ha-lab/commerce-p2.sql
   psql -X -U supabase_admin -d postgres -f scripts/ha-lab/commerce-p2-check.sql
   ```
2. 重新构建缓存及 HA Edge 镜像。各席安装缓存时在上文 start 命令追加 `--commerce on`，指定 `--relation sbi_products --ttl 5s`。确认每席指标 ready 为 true 并含 limits，再设置 `HA_EDGE_CACHE_RELATION=sbi_products` 和 `HA_EDGE_COMMERCE=on`，按现有流程重建 Edge。两端均默认关闭。监控每席 order_hits、order_invalidations、stock_updates、overlays、limits 和 Redis 错误。
3. 商品保持同一分页协议。仅显式 eventual 的 `GET /rest/v1/sbi_orders?order=placed_at.desc&limit=10` 可复用本席同一用户同一 JWT 的结果，最多 2 秒，返回前检查行归属，不写 Redis。库存更新与用户失效约每 20 ms 从主库受限批次读取，游标丢失、DDL、连接异常会清空并停止命中。异步传播和备库回放存在窗口，需要写后立即读时省略 eventual。库存展示仅供参考，下单由主库检查和扣减。
4. `POST /rest/v1/rpc/sbi_buy` 通过独立写队列回源，不缓存、不自动重放。缓存代理中每席最多并行 24 读和 16 写，按上游响应自适应调低并恢复，每类最多排队 256 项、等待 1 秒。队满返回 503。代理不可达时写请求会失败，客户端遇到未知提交状态应先按订单 ID 核实结果。其他 RPC 继续走原路径。
5. 回滚时先停实验流量并关闭 Edge 两个开关，摘除 P2 代理。运行下列命令恢复实验模型的 P1 函数和触发器，随后按 P1 步骤重建缓存和入口。此命令仅恢复标准实验定义。
   ```sh
   psql -X -U supabase_admin -d postgres -v sbi_commerce_lab=on -v uninstall=on -f scripts/ha-lab/commerce-p2.sql
   ```

## P3 商城实验模式

仅限已安装 P2 的固定实验模型，默认关闭。保持单主同步提交，独立使用以下两个开关。与 P2 对照时同时开启。

- 设置 `HA_EDGE_AFFINITY=on` 并保留 `HA_EDGE_COMMERCE=on`。商品按分类、订单按会话令牌做 rendezvous hashing，同一键优先选同一席，席位退出、摘流或触及配置的容量上限时可选择其他健康席。令牌只用于计算路由，不作为认证依据。写请求仍轮询。可改用 `HA_EDGE_AFFINITY=balanced`，当首选席在途数大于当前最空闲可用席的两倍加 32 时，把该次读取分给最空闲席。只统计当前 Edge 进程在途数，不协调多入口计数。该开关仅分配已有席位的请求，扩缩容见[运行中分批扩缩容](ha-preflight.md#运行中分批扩缩容)。
- 每席部署缓存时同时指定 `--commerce on --batch on`。仅固定的 `POST /rest/v1/rpc/sbi_buy`、标准 JSON 请求体（例如 `{"sku":42,"oid":"00000000-0000-0000-0000-000000000042"}`）、有效 HS256 用户 JWT 和允许的请求头可进入批写。其余请求继续由原网关授权处理。每席最多 3 条独立写连接，合并窗口 2 ms，最多 64 笔。指标 `batch.rows / batch.calls` 表示每批平均订单数，`batch.failed` 包含提交状态未知的请求。用同一用户、SKU 和订单 UUID 查询或重试，切勿重新生成 UUID 重试。已有订单记录保留期间，同一订单只扣一次库存；同一 UUID 更换用户或商品会冲突。批次异常时不自动重放。

批写由缓存代理验证用户后直接调用主库函数，跳过 PostgREST 的请求钩子。不得用于依赖这些钩子、动态用户状态、额外网关授权或自定义 JWT 声明的业务。专用账号能代表用户提交订单，禁止授予客户端、普通数据库用户或监听服务。只允许可信代理接入。启用前检查缓存密钥和 JWT 发行者、受众、角色与上游一致。仅在隔离实验库内执行以下步骤。

1. 先暂停实验流量。在主库通过受信任的 psql 会话一次性执行下列命令，密码通过交互提示设置。
   ```sql
   CREATE ROLE sbi_batch_writer LOGIN NOINHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS;
   GRANT CONNECT ON DATABASE postgres TO sbi_batch_writer;
   \password sbi_batch_writer
   ```
2. 检查所有可升主节点的 HBA 已为该账号加载私网 TLS/SCRAM 规则。仅开启 WriterAccess 的新配置包含此规则。新建私密文件 `batch-url`，权限同 database-url，使用独立账号、postgres 数据库、可信主机名、`sslmode=verify-full`、正确根证书和可写主库地址。多主机 DSN 应包含可接管的候选节点。
3. 审核并安装函数，检查授权、重复请求、售罄及库存核算。随后重新构建两类镜像，并按上述开关启用代理与 Edge。以标准请求检查批写指标确有增长，单看 ready 只能证明监听器已就绪。
   ```sh
   psql -X -U supabase_admin -d postgres -v sbi_commerce_lab=on -f scripts/ha-lab/commerce-p3.sql
   psql -X -U supabase_admin -d postgres -f scripts/ha-lab/commerce-p3-check.sql
   ```
4. 回退前暂停请求并排空代理，关闭亲和路由和批写开关，移除批写凭据挂载，使用 `-v sbi_commerce_lab=on -v uninstall=on` 重新执行 commerce-p3.sql，再恢复 P2 代理。卸载后 P2 不支持幂等重放。要继续回退到 P1，按上节处理。

可选订单分区只用于空实验库。先建立标准实验角色，在第一次初始化数据前用 `-v sbi_commerce_lab=on` 执行 commerce-p3-partition.sql，随后依次初始化数据、执行 commerce-optimize.sql、cache-watch.sql、commerce-p2.sql、commerce-p3.sql，再执行 commerce-p3-check.sql 和 commerce-p3-partition-check.sql。按 customer 哈希创建 16 个分区，通过同事务注册表保持全局订单 ID 唯一。分区仍位于同一个 PostgreSQL 集群。脚本不在线迁移已有订单，也不增减写主机。回退分区布局需另建普通实验库，P3 函数卸载不会更改物理布局。

## P4 订单读连接池与过载保护

可选模式仅限上述固定商城。需至少两台配置了受管备库延迟保护的可读备库。私有订单查询在缓存代理内验证 JWT，访问专用 PostgreSQL 连接池，绕过 PostgREST 的自定义钩子。仅允许已确认依赖用户 UUID 的标准订单 RLS 模型。代理凭据可切换到 authenticated 角色，必须按高敏凭据保管。启用前确认缓存代理和上游 JWT 发行者、受众、有效期、密钥一致。

1. 在主库交互创建专用受限登录账号。确保没有额外的角色成员关系、表权限和 BYPASSRLS。检查每个候选节点的 TLS、HBA、`sbi_read_guard.require_fresh_replica()` 和订单 RLS。新建 WriterAccess 配置允许该角色按同网段 TLS/SCRAM 接入。已有节点需按部署流程滚动更新。
   ```sql
   CREATE ROLE sbi_order_reader LOGIN NOINHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS;
   GRANT CONNECT ON DATABASE postgres TO sbi_order_reader;
   GRANT authenticated TO sbi_order_reader;
   \password sbi_order_reader
   ```
2. 在对应席位的私密目录新增 `order-urls`，权限同 batch-url。逐行提供 2–3 个不同主机的 PostgreSQL URL，每个只包含一个主机。例如 `postgresql://sbi_order_reader:PASSWORD@standby-b:5432/postgres?sslmode=verify-full&sslrootcert=/run/cache/pg-ca.crt`。端点应直接指向对应实例，用户名密码按 URL 编码。每席每备库最多两个额外连接，三席合计每备库额外六个，需预留资源。角色变化后检查并更新地址列表。
3. 在 P3 的缓存安装命令追加 `--read-pool on`，原 `--commerce on --batch on` 保留。受管 HTTP 读回源仅使用本席，动态调整在途上限（初始 24，16–40），队列最多 640，等待最多 1 秒。直连订单池单独限 640 个请求，优先选择在途较少的健康备库。每次在同一个只读事务中切换角色、设置请求身份、检查备库新鲜度并读取本人最近 10 单。短时拒绝时可尝试其他备库，总预算 1 秒、最多 3 次。没有合格备库时拒绝冷读。缓存仍遵循短 TTL 和异步失效，要求强一致时不要使用 eventual。
4. 该模式每批下单最多 24 笔，写队列最多 512 笔，等待上限仍为 1 秒。商品仅针对明确的 PT503 备库拒绝且没有 Retry-After 的合格 GET 尝试有限恢复，不重放写入。关注 `limits.read.queue_full/queue_timeout`、`replicas` 下各备库的 active、wait_us、query_us、failed 和 cooldown，以及 batch.rejected、batch.failed。累计时间须按窗口差值除以调用数。自动伸缩另见[配置说明](ha-autoscale.md)。
5. 回退时摘流并去掉 `--read-pool on`，重新创建代理，不挂载订单 DSN。恢复 P3 的 PostgREST 路径和原有写队列上限。确认无在用连接后可撤销账号角色。独立写库的[分片实验](commerce-shard-lab.md)与这一主备部署分开运行。

## V2 P6 商城缓存与预算（默认关闭）

保持原有 Commerce 表结构和事件队列。重建包含 P6 代码的代理镜像，先在隔离环境验证。沿用上面的 P4 安装命令及私网、只读凭据和 TLS 要求，额外传入 `--p6 on`。直接运行容器时对应 `CACHE_P6=on`。必须同时启用 `--commerce on`。各席配置相同的项目 ID、JWT 验证策略和 Redis，Redis 账号仅对本项目键开放 GET、SET 及 EVAL。先摘流一席再更换，核对 ready 和指标后恢复。回退按同样流程去掉开关，原有键与 P6 租约键分开，无需清理 Redis。

- 商品列表先查本席内存。未命中时通过 Redis 单键 Lua 脚本读取签名页或取得 125 ms 的随机租约。其他席短暂退避并等待结果，超出等待预算会自行读取。租约过期、丢失或被替换后，旧持有者不能覆盖新页。Redis 异常时退回本机路径，短暂离线不会取消数据库新鲜度校验。该机制减少并发回源，无法保证每次冷读全局只调用一次。
- 只有固定策略下完整 Bearer 摘要相同的成功校验才可在同一 Unix 秒复用。商品数据仍须是所有已授权用户可见的公共表示。订单数据不会写入 Redis，按用户及会话摘要在本席最多保留两份。写入回执发出前先摘除本席相关缓存。跨席通过原有提交事件更新库存和失效订单。正在合并的订单请求被提交事件打断后可合并补读一次。读入口仍是最终一致性，不承诺立即读到自己的写入。
- 启用 `--read-pool on` 时，每席每备库最多 2 个订单连接，三席合计每备库最多 6 个。连接繁忙时每次可发送最多 8 个已排队的读事务，每个事务单独设置角色、JWT claims、校验备库及执行 Sync。每席订单在途上限 640。商品读网关严重过载时下调许可并限制新排队请求，恢复后分步增加，最高 40。只有明确表示备库不新鲜的合格商品 GET 可有限重试。
- 同时启用 `--batch on` 和 `--read-pool on` 时，每席下单连接由 3 个减至 2 个，每批上限从 24 调整为 32，队列仍限 512。最多同时处理 64 笔批内请求，原为 72。按最早进入队列的时间计算剩余合并窗口。写入回执丢失时不主动重试。连接预算另需计入 PostgREST、监听程序和管理预留。
- 观察 peer_merged、peer_timeout、redis_errors、order_merged、order_invalidations、replicas 各节点的 flushes 和 pipelined、limits.read 的排队与拒绝，以及 batch 的 queue_us、sql_us、failed、rejected。指标为累计值，应对比采样差值。实测见 [P6 商城对照报告](../superpowers/specs/2026-12-16-v2-p6.md)。

### P6 单主订单失效合并

适用于已安装 P2/P3 的**非分区商城实验库**，单独显式开启。只改商城 SQL 即可，P6 代理无需增加数据库连接。保持原有同步复制、按 SKU 扣库存、UUID 幂等校验和事件消费协议。普通 Supabase 项目以及按用户哈希分区的实验库不使用此脚本。

先摘流并停用相关代理，沿用已有 listener 角色。在仓库根目录操作，psql 须连接专用实验主库并使用 supabase_admin。安装会对两张业务表短暂加锁。先按实际环境设置 listener。

```sh
psql -X -v sbi_commerce_lab=on -v listener="$listener" -v p6_bulk=on -f scripts/ha-lab/commerce-p2.sql
psql -X -f scripts/ha-lab/commerce-p3-check.sql
psql -X -f scripts/ha-lab/commerce-p6/check-bulk.sql
```

检查通过后重启原代理并确认 ready。回退时再次摘流，改为 `-v p6_bulk=off` 重跑第一条命令和 P3 检查，然后恢复流量。不传 p6_bulk 也使用逐行失效。切换前后保留已安装的批量下单 RPC，不执行 P2 卸载。切换到分区实验前必须回退。

新订单按一次 INSERT 的实际新增行合并，去重买家 UUID 后将一条消息写入原有事务队列。重复订单未新增时不产生该事件。不同事务通过事务号分桶，同一用户并发下单不再必然争用一行。不同事件碰撞或一次新增超过 256 行时保守清空订单缓存。更新、删除仍使用行触发器，库存仍按商品记录。聚合只用于失效通知，不合并订单数据或不同用户的授权。事件消费批次过大或监听异常仍会停止使用不可信缓存。

### P6 库存事件与同步提交

仅用于上一节的非分区商城实验库。重建缓存代理后，P6 且启用受保护批量写入时，上一批不足 6 笔保持 2 ms 窗口，6 至 11 笔为 3 ms，12 笔以上为 4 ms。已排队时间抵扣窗口，满 32 笔即提交。原有连接、队列、请求超时和写入不重放约束不变。P6 的商品 GET 只在识别出明确的新鲜度 PT503 时有限重试，接受没有 Retry-After 或仅一个值为 0 的响应。仍不自动重放带正等待时间、日期或歧义提示的响应。

库存合并是单独的 SQL 选项，默认关闭。先停止代理，按上节设置 listener，在专用主库执行以下命令。

```sh
psql -X -v sbi_commerce_lab=on -v listener="$listener" -v p6_bulk=on -v p6_stock=on -f scripts/ha-lab/commerce-p2.sql
psql -X -f scripts/ha-lab/commerce-p3-check.sql
psql -X -f scripts/ha-lab/commerce-p6/check-bulk.sql
psql -X -f scripts/ha-lab/commerce-p6/check-stock.sql
```

库存变动只将受影响的商品 ID 写入同一事务的持久队列。串行消费时，通过只向原有无登录队列角色授权的 id、stock 两列视图，从主库同一快照读取最新库存，避免延后处理的旧事件覆盖新值。商品字段必须与实验库的六列结构匹配。非库存字段变化、ID 变化、队列冲突或超过 256 行均采用整页失效。检查通过后重启代理，确认 ready。回退库存合并时停止代理，以 p6_bulk=on、p6_stock=off 重跑安装和前两项检查。切换时未处理的库存标记统一转成商品缓存重置，保留待消费的订单失效事件。

以上优化不调整 synchronous_commit、fsync、full_page_writes、同步备库名单或 256 KiB 回放保护阈值。异步读取仍是最终一致性，要求写后立即可见的请求应走写主。详见 [WAL 复测](../superpowers/specs/2026-12-16-v2-p6-wal.md)。
