# P6 迁移切换与恢复地域激活

> 历史记录。原生 HA 实验、离线迁移和区域恢复工具已退出主线，以下旧命令不适用于当前发行包。当前操作见 [V3 手册](k3s-v3.md)。

[切换工具](../../scripts/ha-cutover.py)编排单机升集群、集群退回单机和无源站异地接管。数据库和对象复制使用本仓库脚本。入口、外部隔离、密钥托管、目标部署和实际流量变更需要提供下述**受信任的站点适配程序**。仓库提供[专用 Nginx 与 systemd 适配器](ha-site.md)，普通迁移可接入[专用 systemd 写网关授权程序](ha-migration-guard.md)，由站点准备受控网关和隔离部署单元。缺少适配程序时不能激活。不得将测试程序或固定成功回执用于真实切换。

## 迁移计划

Linux、Python 3.10+。先准备[数据库复制](ha-postgres-migration.md)和[Storage 对象迁移](ha-storage-migration.md)所需工具、源库专用复制服务和私有凭据。仅准备配置，工具会自行创建预复制状态和数据库副本。密钥从独立渠道交给适配器，禁止写入 JSON 计划或回执。签名身份和 pgsodium 根密钥的 SHA-256 指纹须通过独立清单核实，双方按相同字节格式计算。示意文件中的摘要须替换。

```json
{
  "projectId": "source-project",
  "systemId": "7412345678901234567",
  "origin": "https://db.example.org",
  "direction": "to-cluster",
  "signingSHA256": "<64 lowercase hex>",
  "pgsodiumSHA256": "<64 lowercase hex>",
  "storage": "/secure/storage-plan.json",
  "serviceFile": "/secure/source.conf",
  "service": "migration-source",
  "binDir": "/usr/lib/postgresql/17/bin"
}
```

退回单机使用 `to-standalone`，同时反转 Storage 方向。仅在已确认没有 Storage 租户时使用 `"storage": null`。适配器应在隔离前根据独立登记的计划摘要核对项目、方向、两端地址与实际租户，禁止通过省略配置漏迁对象。使用绝对路径、受保护的 0600 文件和不可由其他用户修改的程序及父目录。

无源站时先执行[地域重建](ha-region-cluster.md)。保留计划中的项目、系统标识、地址和两项密钥指纹，将方向改为 `region`，删除 `storage`、`serviceFile`、`service`、`binDir`，改填下面三项。

| 字段 | 来源 |
| --- | --- |
| `recovery` | 重建出的绝对目录，包含 `isolated.json` 和 `pgdata/` |
| `manifestSHA256` | 异地独立保管的原始清单 SHA-256 |
| `destination` | 预先批准的目标 S3 配置规范 JSON 摘要，与重建脚本的 `storage.digest(cfg)` 算法一致 |

此路径只读取本地恢复材料并调用适配器，不连接旧站。必须由独立控制面证明旧站即使重启也没有业务写权限。域名转向、心跳丢失或旧站网络不可达均不足以证明隔离。恢复数据的时间边界由备份决定。

## 运行与恢复

```bash
umask 077
install -d -m 0700 /secure/cutover-01
cutover=(python3 -I -B scripts/ha-cutover.py)
opts=(--state /secure/cutover-01 --plan /secure/plan.json --adapter /secure/site-adapter --confirm source-project)
"${cutover[@]}" stage "${opts[@]}"
"${cutover[@]}" status --state /secure/cutover-01
# 核对 ready 状态、停写证明、目标健康和恢复边界后执行
"${cutover[@]}" commit "${opts[@]}"
```

- `stage` 隔离目标、预复制、排空并隔离源端、封存对象、复制数据库、受控启动和核验目标。地域重建从外部隔离开始。到达 `ready` 后业务入口保持关闭，停写窗口包含整个最终数据库复制和人工确认时间。
- `commit` 重新核验隔离，持久化交接意图，再按封存摘要与数据库清单交接对象。之后只允许向前恢复。切换响应丢失时重复运行同一命令，会先读取实际路由；已切至目标时仅复核健康和源站隔离。切换后健康失败保留现场并修复目标，禁止直接回切陈旧源站。已有新写入必须另建反向同步或恢复任务。
- 在进入 `handoff` **之前**可执行 `"${cutover[@]}" abort "${opts[@]}"`。已登记对象封存摘要时先取消该次封存，核对取消回执后，适配器再持久撤销本次目标启动和切换权限，确认没有对外写入。正常迁移才可恢复源站。地域重建取消后入口仍关闭、旧站仍隔离。副本及对象状态保留用于排查，禁止单独交接或重新利用已取消的尝试。
- `status` 仅读取本地进度。中断后沿用原命令、目录、配置和适配程序，工具复查摘要，数据库复制无回执时保留旧目录并另建副本。不要并发直接调用下层复制脚本。独占锁只覆盖本地工作目录，跨主机互斥由站点适配器保证。旧地域重新上线时应保持拒写，重新登记并同步后才可加入。不能通过删除状态文件或重新生成尝试编号绕过旧站隔离。

## 适配程序接口

工具无 shell 地调用 `--adapter` 指定的可执行文件。每次通过标准输入传入一个 JSON 对象，标准输出必须在 600 秒内返回一个不超过 64 KiB 的 JSON 对象并正常退出。长任务由适配器在外部持久化，未完成返回非零并使用相同尝试重试。所有动作按项目、`attempt` 和 `action` 幂等，`inspect` 必须实时读取。互斥、持久防写和过期动作拒绝须在外部强制执行。不得在日志中输出凭据。

每次请求包含六项计划身份字段、`attempt`、`action`、随机 `nonce`、`plan`（排序键、无空格、Python 默认 ASCII 转义的计划 JSON SHA-256）、`fence`、`manifest`、`seal`、`clone`。未生成的值为 null。复制目录为 `clone`，其中含 `pgdata/`。地域请求另带 `destination`、`catalog`、`objects`。响应原样关联 `attempt/action/nonce/plan`，并独立核验和返回项目、系统标识、方向、稳定地址及两项指纹。隔离后所有响应都须携带同一外部隔离代次 `fence`。每次地域响应均须核对目标 S3、对象数量、数据库目录摘要和恢复包摘要，返回对应字段及 `externalFence=true`、`oldRegionDenied=true`、`credentialsVerified=true`。禁止直接回显请求代替实际检查。

| action | 操作与必须返回的状态 |
| --- | --- |
| isolate | 获取项目独占权，目标禁止业务、后台及直接写入。返回 source=active、target=isolated、route=source |
| drain | 关闭入口并排空所有写入，源端仅保留迁移读取、复制和目录锁权限。返回 source=fenced、target=isolated、route=closed、drained=true，签发 1 至 128 位英数字、下划线或连字符的 fence。代次必须保证源写主与停写边界持续不变 |
| fence | 从独立控制面隔离原地域并验证恢复凭据。状态同 drain，drained 表示所有业务写路径已封锁 |
| start | 在新运行目录重建数据库、配置及复制拓扑，交接外部密钥、证书及 Functions。保留原副本。验证唯一写主、WAL 边界、对象、签名与应用就绪。返回关闭状态、drained=true、verified=true、caughtUp=true 和 manifest。地域场景核对备份边界 |
| inspect | 返回实时 source、target、route 和隔离证明。启动后同时返回 manifest、verified、caughtUp。切换后经原地址验证健康并返回 healthy=true |
| switch | 按本次独占权、隔离代次、入口关闭和目标验证结果执行原子条件切换，保证旧站仍拒写。返回 source=fenced、target=active、route=target、verified=true 和 manifest |
| abort | 确保目标停止、未接收业务写入，拒绝迟到请求，返回 discarded=true、target=isolated。普通迁移返回 source=active、route=source。地域恢复返回 source=fenced、route=closed |

本地测试 `python3 -I -B scripts/test-ha-cutover.py` 使用临时文件、模拟复制与站点回执，并对本地测试适配器执行真实子进程调用。没有连接业务站点或切换实际流量。
