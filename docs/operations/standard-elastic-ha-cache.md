# V3 标准三节点 Redis 读缓存

## 适用范围

仅适用于已启用同步主备、独立见证和 Manager 托管 HTTPS 的 Mixed 项目。每个项目显式允许一张低频更新、匿名可读、所有访问者看到相同内容的 public 普通表。不自动选择业务表。单机、旧版 443 外置网关和未配置项目保持原路径。

A、B 各运行一个 Redis 和一个网关缓存代理，A、B、C 各运行一个 Sentinel。缓存代理只监听同 Pod 的 127.0.0.1，直接从项目 Secret 获取固定匿名 JWT 和 Redis 凭据。Redis 和 Sentinel 通过私有 ClusterIP 通信，需隔离不受信任工作负载和网络。该路径使用密码认证，不含 Redis 链路 TLS。不得在 Redis 中存储用户数据、余额、库存真值或幂等账本。每个数据实例限制 32 MiB 缓存、128 MiB 容器内存，使用临时卷，可整组丢弃。禁止向公网暴露 6379 和 26379。

## 一次性准备与部署

1. 检查表所有者为 postgres 或 supabase_admin，anon 具有整表 SELECT，不使用 RLS、继承、分区、依赖请求上下文的过滤逻辑或自定义表示。只有无查询参数的固定匿名 GET 才有机会命中，支持的单个响应最多 128 KiB。带用户 JWT、service_role、非固定匿名密钥、条件头、过滤、分页或 Cookie 的请求绕过共享缓存。订单、用户资料、库存、权限或支付类表不得加入。上线前核对允许的内容，后续列变更也要复审。
2. 三节点均预载 `redis:7.4-alpine`。在可信构建机按目标架构构建代理，A、B 预载下述镜像。镜像拉取策略为 Never，缺失会导致网关更新失败。确认两端镜像和内存后再开始。

```sh
arch=amd64
work="$(mktemp -d)"
CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath -o "$work/cache" ./scripts/k3s/standard_cache_agent
cp scripts/k3s/standard_cache_agent/Dockerfile "$work/"
docker build --network=none --platform "linux/$arch" -t docker.io/sbi/standard-cache:v1 "$work"
docker save -o "$work/standard-cache-$arch.tar" docker.io/sbi/standard-cache:v1
sha256sum "$work/standard-cache-$arch.tar"
```

使用受信任通道分发并核对摘要，在对应节点运行 `sudo k3s ctr images import <归档路径>`。Mac 可用 `shasum -a 256` 核对摘要。

3. 在受信任项目绑定文件 `/etc/sbi/manager/binding` 中添加字段 `"cachePublicTable":"products"`，示例表名需改成已核准的表名。此字段仅表示配置意图。Manager 项目概览显示策略，使用 Deploy HAProxy 或 Sync gateways 应用。浏览器不能任意指定表执行 DDL。部署会创建私有版本表、失效触发器和 `public.sbi_cache_version()`，首次滚动刷新 REST 的结构缓存，并依次更新两台 HTTPS 网关。若已有不匹配的同名对象则停止。操作需短暂锁表，安排在低流量窗口，提前备份。
4. 用测试匿名密钥访问 `/rest/v1/products`，观察 X-SBI-Cache 的 MISS、HIT、COALESCED 或 BYPASS，以及 X-Gate 的 a/b。普通原路径可能没有缓存响应头。确认订单、受限身份和写请求按原接口处理。若需要停用，移除绑定字段，重新 Sync gateways，将两个网关切回直连。不会自动删除数据库对象、Redis 和 Secret。停用后仍有触发器写入开销。改换表、移除对象及恢复备份前需停用、复核归属和清空该项目缓存，禁止直接复用其他项目账本。

## 一致性与容量边界

每次符合条件的读取先向主库发一次版本 RPC。INSERT、UPDATE、DELETE、TRUNCATE 和版本变更在同一事务提交，回滚保留原版本。缓存项按项目、表、匿名身份和随机版本隔离，过期 30 秒仅用于回收空间。填充前后再次比对版本，使用有期限的 Redis 锁合并并发请求。锁超时、过载或主从切换可能导致多次安全回源，不依赖锁保障数据库一致性。并发写入与读取重叠时，读取按核验时的主库快照处理。版本不可用、权限收回、RLS 启用或缓存不可用时回源，不能用旧缓存代替不可用的数据库。不要绕过触发器导入数据。

每张表共用一行版本记录，更新频繁会增加写入竞争。该模式适合数据读取明显比版本查询昂贵的公共目录。正式验收须分别记录成功 QPS、主库版本查询数、业务 SQL 数、P95、CPU、写等待及错误率，不能用合并比例推算 QPS。

## 本地验证

在预载现有 V3 实验镜像及上述 Redis 镜像的 Docker 环境执行 `python3 -IBu scripts/k3s/standard_cache_smoke.py`。脚本使用临时 K3s、真实 PostgreSQL、PostgREST、HAProxy、HTTPS 网关、Redis 和 Sentinel，模拟本机项目绑定及 systemd 存活检查，不调用云 API。

同一临时三节点集群中先执行主库工作负载故障、回归和 102 条订单复验，再在新主库上通过项目执行器部署并复测。两轮各 16 个冷请求，A、B 各处理 8 个，均为 1 次数据回源、15 次请求合并。停 Redis 主实例至确认新主分别为 8.9 秒、8.5 秒。旧主重新加入后拒绝写入。第二轮验证双实例离线后主库回源和缓存恢复。两轮覆盖事务回滚、四类数据变更、查询过滤、订单绕过和匿名权限撤销，第二轮另测 RLS 启用。未模拟公网流量或真实机器断电。
