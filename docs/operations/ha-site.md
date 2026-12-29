# 单一 Nginx 入口的切换适配

> 历史记录。原生 HA 实验、离线迁移和区域恢复工具已退出主线，以下旧命令不适用于当前发行包。当前操作见 [V3 手册](k3s-v3.md)。

[ha-site.py](../../scripts/ha-site.py) 是 [ha-cutover.py](ha-cutover.md) 的 Linux 适配器。适用于专用 Ubuntu 入口主机、由一个独占管理端控制的 Nginx TLS 虚拟主机和 systemd 写服务组。支持单机与集群之间双向迁移，以及原站失联的地域恢复。域名和证书不变，切换私网 HTTP upstream。入口与控制端必须独立于待隔离的原站。

**运行限制**　切换会重启本机整个 nginx.service 来关闭旧连接，已有 WebSocket 会断开。禁止与其他业务、自动生成相同站点配置的 Nginx Agent 或多入口负载均衡器共用。网络层须禁止绕过入口访问应用。普通迁移可使用[专用写网关授权程序](ha-migration-guard.md)。需直连数据库或对象、存在绕行写权限的站点须另行接入符合下述协议的独立控制面。缺少这些条件时不要执行。

## 站点准备

1. 为每次迁移建立新的、入口主机独占的 0700 控制目录，例如 `/srv/ha/attempt-01`，由执行者持有。保留已完成及已取消的目录，禁止恢复旧快照或删除记录重用。执行者需要管理 nginx.service、列出的 systemd 单元及访问 Docker 上下文的权限。所有配置和密钥放在可信目录，文件权限 0600，程序 0700。仅地域重建子进程使用系统账户数据库指定的 root HOME。提前为 root 配好专用 Docker 上下文与非交互凭据，不传递 SSH_AUTH_SOCK 或当前登录者的 HOME。
2. 根据独立清单核准迁移计划、项目、地址、Storage 范围、原站与目标身份，以及两份密钥原始字节的 SHA-256，以 `sha256sum` 记录 guard 程序摘要。计划摘要按[切换协议](ha-cutover.md#适配程序接口)计算。登记所有本机写服务为不同的 `supabase-*.service`，单元从系统 vendor 目录安装，必须可 mask、enable，使用 `ActiveState=active` 的长驻服务或 RemainAfterExit 单元。不要把数据库、复制服务或 Nginx 列入写服务。普通迁移的源服务初始为 enabled 且 active。地域恢复将 source 服务列表设为空。
3. 配置示例 `/secure/site.json` 如下。source 和 target 填写互异的私网 IPv4 服务地址，可以使用私网 Kong 或 HA Edge 的受控地址。healthPath 必须通过真实业务链路返回 HTTP 200，禁止缓存、重定向或使用入口静态健康页。

```json
{
  "planFile": "/secure/plan.json",
  "plan": "<计划摘要>",
  "authority": "/srv/ha/attempt-01",
  "include": "/etc/nginx/ha/bee.inc",
  "source": "10.4.1.10:8000",
  "target": "10.5.1.10:8000",
  "healthPath": "/health",
  "writers": {"source":["supabase-source.service"], "target":["supabase-target.service"]},
  "signingFile": "/secure/signing.material",
  "pgsodiumFile": "/secure/pgsodium_root.key",
  "guard": "/secure/independent-guard",
  "guardSHA256": "<校验程序摘要>"
}
```

地域恢复还要提供 `control`、`controlSHA256`、`controlConfig`、`controlConfigSHA256`，对应[地域控制器](ha-region-control.md)脚本和登记配置的绝对路径及文件摘要。控制器必须和 ha-rebuild.py 同目录。登记中的 targetUnits 与 writers.target 顺序也要一致，rebuildConfig 和 rebuildSHA256 分别绑定站点的 rebuildConfig 和 rebuildConfigSHA256。另提供 `rebuild`、`rebuildSHA256`、`rebuildConfig`、`rebuildConfigSHA256`，分别是 [ha-rebuild.py](ha-rebuild.md) 和配置的绝对路径与文件摘要。配置需在确认恢复目标前完成，保留原始恢复目录。适配器会调用该工具的 start、inspect 和 stop 并核对三席位、密钥、目标租户及恢复边界。

4. 在专用 Nginx 的 http 块定义 `map $http_upgrade $sbi_connection { default upgrade; '' close; }`。在该域名的 TLS server 块放置 `include /etc/nginx/ha/bee.inc;`，保留正确证书，去掉重复的 location 路由。先生成初始片段到新文件，核对内容后安装、执行 nginx -t 并加载。以下命令仅为普通迁移生成片段。地域恢复必须使用 `--closed-include` 生成始终返回 503 的初始入口。

```sh
export HA_SITE_CONFIG=/secure/site.json
scripts/ha-site.py --source-include
```

生成的 `/_sbi_route` 仅返回配置摘要，实时探针使用原域名、系统 TLS 信任库和随机参数核对内存中的路由。原地域已丢失时在**隔离的恢复入口**仅预装 closed 片段。所有地域操作从关闭状态开始，首次获取独占权前检查磁盘与实时入口均处于关闭状态。所有阶段都需能从入口机按原域名探测该虚拟主机。

5. 保持 HA_SITE_CONFIG 指向同一文件，在[切换命令](ha-cutover.md#运行与恢复)中使用 `--adapter /opt/supabase/scripts/ha-site.py`。每次操作会检查已固定的计划、凭据和独占状态。普通迁移先屏蔽目标写服务，再关闭路由、屏蔽原写服务。切换时重新核验证据，启用目标写服务，安装新路由并从原地址验证。整次切换需在原协议的 600 秒超时内完成，长任务应持久化并按相同尝试重试。

## 独立 guard 协议

guard 是站点信任边界，不能使用测试替身或原样回显请求。适配器直接执行固定摘要的程序，标准输入为[原请求](ha-cutover.md#适配程序接口)外加 `operation` 与每次重新生成的 `challenge`。程序需从独立系统取得实际证据，以 JSON 回应，在 240 秒内退出，失败返回非零。执行环境仅有 PATH、LC_ALL，凭据从独立的受保护配置载入。控制面必须按项目和尝试持久排他、禁止旧代次恢复写入、拒绝重放，并对中断重试保持幂等。

| operation | 动作和证据 |
|---|---|
| acquire | 在任何本地变更前获取独占权，确认目标无业务写入。地域恢复必须先取得持久外部隔离代次 |
| isolate | 禁止目标的所有绕行写入、远程任务与直连 |
| drain、fence | 普通迁移排空并阻断源写，保留迁移复制与目录锁权限。地域恢复再次确认外部隔离 |
| inspect | 只读实时复核。原站停写后应始终返回同一隔离代次 |
| start | 普通迁移从 clone 的新副本部署目标库，地域恢复使用已启动的隔离拓扑。恢复应用、证书和独立密钥，验证数据库、对象、签名、业务探针与唯一写主，保持对外隔离 |
| activate、active | 按独占权、隔离代次和清单条件授予目标业务权限，active 只读复核。原站始终被阻断 |
| abort、discarded | 持久撤销本次目标写权限并确认未接收业务写入，普通迁移才允许恢复原站。discarded 只读复核已撤销状态 |

所有响应关联 projectId、systemId、attempt、plan、operation、challenge，返回 exclusive=true 和实际 source、target。source 为 active 或 fenced，target 在 activate 和 active 时为 active，其余为 isolated。源端被隔离时要求 drained=true 和 fence。start、就绪后 inspect、activate 和 active 要求 verified、caughtUp 均为 true，返回实际 manifest、seal、signingSHA256、pgsodiumSHA256。地域每次额外核对并返回 destination、catalog、objects、manifest、externalFence=true、oldRegionDenied=true、credentialsVerified=true。取消后需 discarded=true。禁止将不可达、服务停止或入口关闭当成外部防写凭据。

## 中断恢复

普通阶段重试原命令。若切换已写入意图，操作中断且只读检查无法确认，在同一控制目录、独占权和凭据下核对原站仍被隔离，执行 `scripts/ha-site.py --resume-switch`，随后重新执行原 commit。该命令只能完成已经登记的切换，不能开启新尝试。进入切换意图后始终禁止取消，入口配置漂移、密钥不匹配或健康异常时先修复并复查。新站出现写入后须通过新批次同步或还原。

本地运行 `python3 -I -B scripts/test-ha-site.py`。测试使用临时路由和控制文件，系统服务、独立证据与实时网络为模拟，未操作部署环境。


## 独立授权机与持续检查

AWS 专用地域可使用[独立授权机](ha-guard.md)和[应用部署](ha-region-apps.md)。在上述配置中删除 guard、guardSHA256 两项，改用以下四项。SSH 使用固定命令和单独的受限密钥，严格核对主机公钥。source 写服务列表为空，目标地址必须与应用配置完全一致。其他平台仍需按协议实现授权。

```json
{
  "guardPeer": "supabase-guard@guard.example.org",
  "guardKey": "/secure/site-guard.key",
  "guardKnownHosts": "/secure/guard.hosts",
  "guardKnownHostsSHA256": "<主机公钥文件摘要>"
}
```

[安装入口角色](ha-delivery.md#地域角色安装)后将站点文件保存为 `/etc/supabase-ha-site/app.json`，以实际项目 ID 替换 app，文件由 root 持有，权限 0600。手工操作与计时器必须使用同一路径、同一配置和同一个控制目录。执行 `systemctl enable --now supabase-ha-region@app.timer`。尚未切换前不会开放流量。切换过程中如操作进程退出，下一轮检查会尝试关闭本地入口并屏蔽写服务。排查后只能显式执行原有 --resume-switch。

激活后每轮检查当前路由、写服务、复制回放、控制器、见证任期及独立授权。[同步选主](ha-region-control.md#恢复后的自动选主)期间，仅在确认原主已退出且控制器、见证和当前任期有效时进入 electing，屏蔽本地写服务并关闭入口。计时器确认新主、剩余从库、选举修订和应用连接后可自动重新开放。其他检查失败时进入 quarantined，尝试屏蔽写服务并切换到 503，后续检查不会自动重新开放。仅在确认属于暂时错误且原任期和独立写权限仍有效时，使用相同 HA_SITE_CONFIG 执行 `/usr/local/lib/supabase-ha/ha-site.py --restore-traffic`。恢复前后会再次校验，不会授予新任期。任期失效、授权已撤销或状态不明时保持隔离，按最新数据另行恢复。使用 `journalctl -u supabase-ha-region@app.service` 核对失败，配置损坏、入口宕机或系统服务操作失败时须独立确认实际隔离结果。
