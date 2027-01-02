# Dokploy 单机托管 Supabase、BGSGS 与 Colyseus

设计提案，尚未部署。核对基线为 SupabaseInstaller 74b91aab 加当前工作区、BGSGS e3c1790（RC62 开发基线、数据库 040）。两个仓库独立发布。下文路径以所在仓库为根目录。

## 1. 部署单位

一个 Dokploy Blueprint 创建一个 Compose 应用，包含数据库、游戏服务和实时对局三组组件。新安装默认一个 PostgreSQL、一个 Redis、一个 Multiplayer API 和一个常驻 Colyseus 进程。一个进程承载多局。开发者账户下有多个 Project，每个 Project 有多个 Environment。创建游戏只写业务数据。需要隔离生产和测试基础设施时，分别安装两个独立模板实例。

单 Compose 可以统一生成凭据、引用服务名、控制初始化次序，避免三次导入和复制密钥。代价是整栈重建可能中断对局。禁用生产自动发布，发布前检查受影响服务并排空对局。首次需要独立发布游戏进程时先拆出 Authority。

```mermaid
flowchart LR
  SDK[Unity / Godot / Web / CLI] --> T[Dokploy Traefik]
  T -->|api 域名| K[Kong]
  T -->|房间专属分片域名 WSS| A[authority-a 2567]
  K -->|普通游戏和开发者请求| E[bgsgs-edge 9000]
  K -->|多人和登录请求| M[multiplayer 9000]
  K --> S[Auth / Storage / Realtime / REST]
  C[clock] -->|私网 poll| E
  E --> DB[(PostgreSQL + pg_cron)]
  S --> DB
  M --> DB
  M -->|私网 seat 2568| A
  A -->|私网结算| M
  M --> R[(Redis)]
  A --> R
```

## 2. 模板与制品

在 Installer 增加 blueprints/bgsgs/，按 [Dokploy 模板规范](https://dokploy.github.io/templates/) 生成 docker-compose.yml、template.toml、meta.json 和图标。先用私有模板目录或导入包验证，无需提交公共市场。模板只引用可拉取的锁定镜像，不要求用户克隆两个仓库、执行 npm 或挂 Docker Socket。

| 产物 | 来源与处理 |
|---|---|
| Supabase 服务、文件挂载、JWT 生成 | 对照 [Dokploy Supabase 模板](https://github.com/Dokploy/templates/tree/main/blueprints/supabase) 和 Installer 的官方快照，构建时锁定一个兼容版本。检查 JWT 到期日、数据库扩展、Realtime 和 Storage 初始化。去掉固定容器名和宿主机端口 |
| bgsgs-init | 打包 psql、Python 验证器、BGSGS 的三份 shared 制品及独立受信发布摘要。仅安装任务可读数据库管理凭据 |
| bgsgs-edge | 将 BGSGS 的 dist/native/function 与固定 Edge Runtime、入口分发文件和依赖缓存打成独立系统镜像。保留普通用户 Functions 的独立运行环境，不共享系统密钥 |
| multiplayer 和 authority | 以 BGSGS 仓库根为构建上下文，分别使用 multiplayer/Dockerfile、authority/Dockerfile。生产镜像锁摘要，验证目标 CPU 架构 |
| clock | 小型私网唤醒服务，仅有时钟令牌和 Edge 地址，记录最后成功时间。复用原 poll 语义 |
| redis | 专用私网实例，独立凭据，供目录、负载和队列索引使用。玩家财产和已分配房间以 PostgreSQL 为准 |

发布流水线生成一份版本清单，将 Supabase 快照、数据库包摘要、Edge、MP、Authority、网关配置、模板版本绑定。验证后再发布模板。禁止启动时下载 latest。模板更新与已安装实例升级分开，升级沿用原卷、域名、安装标识和凭据。

**操作者输入**　具备 Dokploy、可用 DNS、HTTPS 和镜像拉取权限。配置 API 与首个 WSS 域名，例如 api.example.com 和 room-a.example.com。模板可生成测试域名，正式域名要同步更新 Traefik、Supabase 外部 URL、允许的回调和节点目录。SMTP、TURN、支付、外部身份提供方按需配置，缺失时明确禁用对应能力。

**持久化**　数据库、数据库配置、Storage 使用实例独立 named volumes，核对上游其他持久目录。静态配置走模板 mounts 或镜像。避免将数据放进 Git 检出目录或 ../files。Dokploy 删除服务可能清除该目录，详见 [Compose 挂载与删除行为](https://docs.dokploy.com/docs/core/docker-compose)。禁止使用 fresh volumes 升级。数据库使用一致性备份，另存对象、密钥和版本清单到异机，定期隔离恢复。

## 3. 从空机到可用游戏

1. 模板首次生成 Supabase 配套密钥、bgsgs_edge 密码、Redis 密码、Authority 回调密钥和独立 CLOCK_TOKEN。时钟令牌可用 64 位随机十六进制串。凭据逐服务注入，避免全量 env_file。重部署不重新生成。
2. 启动数据库及 Auth、Storage、Realtime 等基础依赖。等待实际表、RLS、逻辑复制、pg_cron 目标库、pgcrypto 和 realtime.topic() 可用。先创建私有桶 bgsgs-player-files。用有界重试处理启动竞态，超时报出失败项。
3. **补齐 BGS 身份依赖**。BGSGS 的 supabase/production/preflight.sql 要求 public.beegame_profiles(user_id uuid) 和 public.beegame_projects(id text, owner_id uuid)。空白 Supabase 缺少它们。新装需新增受版本控制的最小身份适配迁移，关联 Auth 身份、开启 RLS、禁止客户端修改归属。另提供私有首次开户命令，绑定已验证的 Auth 用户、创建其项目并通过现有管理接口初始化 dev 环境。重复调用复用记录，冲突失败。已有 BGS 库只检查兼容性与所有权，禁止覆盖。实验室 bootstrap.sql 会改平台密码，不可直接使用。
4. init 仅对本部署新建空库自动登记安装 ID、库名和系统标识。非空未认领库停止，单独执行接管。直连 supabase_admin，校验可信摘要和目标身份，运行 system_database.py 的 migrate 预演、应用，配置受限登录，再 schedule --require-recovery 预演、应用，最后 health。040 基线检查 writer、schemaMatches、14 个任务、3 个补偿任务和无失效任务。更新 PostgREST 缓存。失败保持未就绪，修复后重跑，不清库。
5. Redis 就绪后启动 authority-a 注册目录。MP 依赖数据库初始化成功和 Redis，Authority 启动不等待 MP ready，避免循环。Edge 与 MP 就绪后启动 Clock。Compose 用 service_healthy、service_completed_successfully 加应用内重试。Kong 仅在所需后端可用时开放业务，维护期间关闭写流量。
6. pg_cron 生成任务，Clock 私网 POST /bgsgs/v1/internal/poll，携带 X-BGSGS-Clock。当前 competition.js 的 pollJobs 已处理 match 与 reset。不要同时启用实验栈 direct match 定时器。验收必须覆盖超时匹配、任务补偿和回执。若共享 poll 不能正确分配在线分片，先修正分配逻辑再放行。
7. 输出服务地址、版本、健康报告。开户后生成仅包含 endpoint、supabaseAnonKey、project、environment 的 game.json。开发者凭据走单独受保护通道。安装健康与首次开户分开，不能把第一个公网注册用户自动设为管理员。

**范围**　首版一键目标是完整可运行的游戏后端。开发者登录与创建项目是安装后的业务操作。BGSGS 的 workers/bgsgs/worker.js 和 wrangler.jsonc 依赖 Cloudflare Worker 绑定及限流。已有团队可单独接入 Worker。完全自托管控制台需另做运行时适配并验证登录、限流和授权，不能只托管 dashboard.html。首版以私有开户工具和现有 CLI 为入口。

## 4. 流量契约

| 公网入口 | 目标和限制 |
|---|---|
| /functions/v1/bgsgs/v1/{auth,friends,lobby,matchmaker,relay,sessions,realtime}/* | Kong 优先路由至 multiplayer:9000，完整保留原始路径（strip_path=false），保留 SDK 认证头 |
| 其余 BGSGS 玩家、开发者、Agent 请求 | bgsgs-edge:9000，去掉 /functions/v1 前缀，保留 apikey、Bearer、应用权限检查，优先于通用 Functions 路由 |
| /auth/v1、/storage/v1、/realtime/v1 等 | Supabase 原路由，按实际需求开放。Studio 管理入口仅限受信访问 |
| room-a.example.com | 只转到 authority-a:2567，支持 WebSocket 升级和长连接 |
| 内部路径 | 公网拒绝 poll、reset、match、authority、seat 和管理探针，清理外部时钟头，同时检查通用 Functions 旁路。Stripe 若启用仅单独放行签名校验路径 |

MP 和需要解析房间的系统 Edge 使用相同节点映射。示例与 supabase/functions/bgsgs/shards.js 一致，endpoint 不能带路径。

```json
[{"id":"a","url":"http://authority-a:2568","endpoint":"wss://room-a.example.com"}]
```

Authority 设置 BGSGS_AUTHORITY_SHARD=a 和 BGSGS_CALLBACK_URL=http://multiplayer:9000/bgsgs/v1/internal/authority。MP 与 Authority 共用同一 BGSGS_CLUSTER、Redis 地址和回调密钥。Authority 无数据库管理权限。MP 使用 bgsgs_edge 会话连接，保留单独回调池。MP 的 /ready 表示能否接新局，不能据此切断老局回调或重连。数据库、Redis、2568 和 9000 均不映射到公网。

## 5. 两仓取舍

“移出模板”可以立即执行。源码删除另走退役检查。现有安装、其他产品和未合并工作区不随模板变更自动退役。

| 位置 | 处理 | 原因或替代 |
|---|---|---|
| Installer apps/provisioner/internal/officialtemplate、cmd/official-template | 保留在构建端 | 固定上游快照，比较官方组件与 Dokploy 改动 |
| apps/provisioner/internal/secrets、render、dbbackup | 抽取校验和测试 | 核对 JWT 角色、配置兼容、备份及恢复。不要把含宿主路径、端口分配或 Docker Socket 的整个 Provisioner 带入 |
| scripts/k3s/system_database.py | 直接复用并补测试，日后移到中性路径 | 纯 Python 制品验证器，BGSGS scripts/ha-shared-package.mjs 当前指向此路径，迁移时同步更新 |
| scripts/k3s/standard_gateway.py、system_clock.py、system_edge.py、system_readiness.py | 保留规则和测试用例 | 将路径、请求头、轮询、健康规则翻译成 Kong、Compose 和发布检查，删除新制品内的 K8s 调用 |
| apps/manager、apps/web、apps/nginxproxy、apps/provisioner 的常驻服务、deploy/docker-compose.yml | 新安装全部省去 | Dokploy 与 Traefik 接管部署和入口。旧用户仍依赖时保留旧版维护线 |
| scripts/ha-*、deploy/docker-compose.ha-*、apps/haedge、其余 K3s 编排 | 退役候选 | 先抽取仍用的数据库、存储恢复和业务验证逻辑，再按依赖删除。避免按目录名整批删除 |
| apps/oauth-gateway、social-edge、recovery | 单独核查 | 可能有独立用户、登录回调和恢复依赖，不纳入首版，也不默认删除 |
| BGSGS scripts/native-package.mjs、supabase/production、supabase/functions/bgsgs、SDK、CLI | 保留 | 构建 shared-040.psql、shared-clock.psql、shared-health.sql 和函数，复用业务与接口 |
| BGSGS multiplayer/cluster.yml、两个 Dockerfile、authority/registry.mjs | 复用后改造 | 去掉按主机绑定端口、实验 profiles 和本地镜像默认值，单机只启一个固定分片 |
| BGSGS supabase/lab、scripts/native-authority-up.sh、压测脚本 | 仅测试保留 | 实验入口会重建进程、改变调度，禁止作为生产启动命令 |
| BGSGS workers/bgsgs、分析副本、多进程模拟、分条计量 | 按需启用 | 不影响初始模板依赖，不因单机部署删除经过验证的业务能力 |

旧版退役顺序为冻结并标记可恢复版本，盘点运行实例和脚本调用方，迁移一个副本并核对数据、登录、定时任务和域名，确认无旧调用后删除旧入口，再删除无引用模块、测试和文档。旧实例迁移须保留 JWT、数据库标识、对象、开发者归属和原 SDK 地址，切换前停写并停旧 Clock，不能双写。只在新侧尚未接收写入时直接切回旧实例。

## 6. 人数增长时的运维决策

先区分 API 请求量、在线连接、同时对局、单房人数、模拟频率和出站带宽。例如 2,000 名在线玩家中 40% 正在对局，每局平均 8 人，约 100 局。若实测每人下行 20 KiB/s，仅战斗流量就约 131 Mbit/s，不含重传和协议开销。此例是估算方法，不能用作单机承载承诺。

| 观测到的瓶颈 | 首选动作 | 验证 |
|---|---|---|
| 某游戏突发流量挤占共享资源 | 复用项目配额、限制新局和后台报表并发，优先保留回调与结算 | 其他游戏读写延迟、回调积压 |
| 模拟单核忙、tick 超时，主机有空闲核 | 先验证兼容的模拟子进程，或加独立 authority-b | 每局 tick P99、事件循环延迟、同步积压 |
| 主机 CPU 或带宽耗尽 | 将新分片放到第二台计算机，私网连 MP 与 Redis，公网仅 WSS | 新局分布、老局重连、带宽余量 |
| MP 排队或 503，数据库尚有余量 | 增加 MP 实例，必要时拆 callback-only；所有 API 用相同节点目录 | 接新局成功率、连接池等待、结算延迟 |
| 数据库锁等待、磁盘延迟、连接耗尽 | 先查慢 SQL 和热点、限制报表、调整池，再升级磁盘或独立数据库。报表确实影响在线交易时再接分析副本 | 锁等待、写入 P95、活跃连接和备份窗口 |
| 单个项目持续占用大部分资源 | 首先将新大项目独立部署。已有游戏拆迁先验证账户、计量、存档、对象和 SDK 路由可迁移 | 逐项目核账、旧客户端连通、回退演练 |

**加一个分片**　先准备 room-b 的 DNS、TLS 和到 b:2567 的固定路由。扩展所有 MP 和相关 Edge 的节点目录，保留 a，加入 b 的私网 2568 地址和 WSS 地址；确认配置一致后启动唯一 ID 为 b 的进程，验证 Redis 租约及首局。跨机用受保护私网和访问控制，Compose 服务名不跨主机。下线时先暂停新分配，未实现单节点排空时全局暂停新局，等旧局和回调结束再停进程、撤目录与 DNS。禁止直接复制相同分片 ID 或把 WSS 随机分给多个进程。进程宕机会丢失内存中的局，按失败处理，不伪造结算。

**容量基线**　在目标硬件上适配 scripts/native-mixed.mjs、bench-match-chain.mjs、bench-cluster.mjs，使用外部压测机与隔离游戏。分别做混合 API、集中开局、持续对局、重连与同步结算。建议每档稳定 30 分钟，记录首个超标点。初始参考为普通 SDK 操作 P95 ≤ 500 ms、失败率 ≤ 1%，对局另测 tick 预算和网络延迟。以最先触限的负载维度留约 30% 余量规划扩容，峰值持续超过预算即复测扩容。连接预算按 MP 实例数 ×（玩家池 + 回调池）+ Edge 总池 + Supabase 各组件 + 后台任务 + 管理预留计算。按 cluster.yml 的 6+2 示例，三个 MP 就要预留 24 条连接。

## 7. 交付顺序与放行条件

1. **本地 Compose**　制作身份初始化、镜像和网关。空卷安装、重复部署、错误库拒绝、凭据不变、失败重试。无公网内部路径，无管理密钥下发。
2. **业务闭环**　首次开户创建两个项目，验证跨项目和 dev/prod 隔离。两客户端登录、存档、匹配、WSS 入局、断线重连、结算、重复回调只发一次奖励。验证后台重置和匹配任务只有一个执行来源。
3. **Dokploy 模板**　在干净主机导入，确认域名、TLS、挂载、健康依赖和重部署行为。验证同机第二套无端口、卷、凭据冲突。数据库升级前先备份并排空，应用回退仅限 schema 兼容版本。破坏性升级须做隔离恢复和核账。
4. **容量与退役**　加入 b、排空 a、模拟 Redis 短断及 Authority 退出，验证既有分配和回执。完成异机恢复并记录恢复耗时、丢失窗口，再决定旧控制面退役。

本方案接受单机故障停服。增加分片解决容量问题，数据库、Redis 和入口仍各有单点。若未来业务无法接受恢复窗口，单独评估相应组件的可用性需求。
