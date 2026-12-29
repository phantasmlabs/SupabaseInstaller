# 新地域控制器与独立见证

> 历史记录。原生 HA 实验、离线迁移和区域恢复工具已退出主线，以下旧命令不适用于当前发行包。当前操作见 [V3 手册](k3s-v3.md)。

[控制器](../../scripts/ha-region-control.py)接管[恢复拓扑](ha-rebuild.md)的任期保护。它持续复核 A 主库与 B、C 两席的 TLS 流复制、回放边界和密钥，通过独立管理主机见证旧站仍处于隔离状态，在新地域 etcd 保存唯一任期和短租约。仅使用新地域的控制身份，禁止复制旧 etcd、旧租约或旧签名档案。默认固定 A 为写主，也可在首次重建前启用一次自动接管。任一必需证明失效时停写。地域任期独立于 P4 原生写授权。

## 先部署独立见证

见证主机与数据库、控制器分离，管理员提前固定 SSH 主机公钥及新的、独立的三成员 etcd 集群身份。使用专属见证账号，仅允许受限密钥和固定命令。例如在独立账号的 authorized_keys 登记下列前缀，再接控制器的独立 SSH 公钥。

```
restrict,command="/usr/bin/python3 -I -B /usr/local/lib/supabase-ha/ha-region-control.py witness --config /etc/supabase-region/witness.json"
```

将脚本放入可信只读目录。配置、私钥属于执行账号，权限 0600，全部文件用绝对路径，无软链接。etcd 端点启用 v3 HTTPS JSON 网关和双向 TLS，仅允许此见证身份读写 `/supabase/region/<projectId>/` 前缀、申请租约。不得允许控制器直接修改见证数据。使用未被旧地域使用的集群，在可信管理端核对十进制 clusterId。不同 projectId 分开授权。

见证配置示意如下。所有摘要来自独立托管的材料，rebuildSHA256 是完整重建配置文件的原始字节摘要。控制器和见证名称须不同，SSH 密钥只允许该控制器的一个安装实例使用。

```json
{
  "endpoint": "https://dcs.new.internal:2379",
  "clusterId": "123456789",
  "ca": "/etc/supabase-region/ca.crt",
  "cert": "/etc/supabase-region/client.crt",
  "key": "/etc/supabase-region/client.key",
  "proof": "/opt/site/verify-fence",
  "proofSHA256": "<隔离证明程序 SHA-256>",
  "enrollment": {
    "controller": "new-controller",
    "witness": "isolated-witness",
    "clusterId": "123456789",
    "projectId": "app",
    "systemId": "7412345678901234567",
    "manifestSHA256": "<异地恢复清单 SHA-256>",
    "rebuildSHA256": "<重建配置 SHA-256>"
  }
}
```

`proof` 是部署在见证主机的独立只读隔离证明程序。标准输入为 enrollment 全部字段及 attempt、fence、nonce。使用受信设备管理面和外部权限控制面，实时核查本次尝试及隔离代次、旧站数据库和对象写入权限已撤销且不会被自动恢复、控制器独占当前操作。必须在 45 秒内以 JSON 返回所有输入字段和布尔值 `exclusive=true`、`externalFence=true`、`oldRegionDenied=true`。证据不全须拒绝。不能直接回显请求或固定成功值。该程序依赖现场基础设施，凭据仅保存在见证端。独立主机断网、凭据撤销和证明变更均会阻断续租。

使用 [AWS 授权程序](../../scripts/ha-guard.py)时，从见证配置中删除 proof 和 proofSHA256，改用下列 proofSSH 对象。授权机须给此密钥单独登记受限强制命令 `/usr/bin/python3 -I -B /usr/local/lib/supabase-ha/ha-guard.py --proof`。见证无权执行变更命令。独立固定授权机主机公钥，禁用端口转发和终端。授权查询超过 45 秒或向见证请求超过 65 秒会阻断续租。

```json
{"proofSSH":{"ssh":"guard@authority.internal","sshKey":"/etc/supabase-region/guard-client","knownHosts":"/etc/supabase-region/guard-hosts"}}
```

## 控制器接入

在 Linux 入口主机使用 root、Python 3.10+、支持 systemd-run 的 ExecStopPost 服务属性的 systemd。将脚本与重建脚本及其依赖放在同一个受信目录。使用 root 的固定 Docker contexts；SSH 使用不依赖交互和代理的专用私钥。配置示例：

```json
{
  "controller": "new-controller",
  "witness": "isolated-witness",
  "clusterId": "123456789",
  "ssh": "witness@witness.new.internal",
  "sshKey": "/etc/supabase-region/witness-client",
  "knownHosts": "/etc/supabase-region/known_hosts",
  "targetUnits": ["supabase-writers.service"],
  "rebuildConfig": "/etc/supabase-region/rebuild.json",
  "rebuildSHA256": "<重建配置 SHA-256>"
}
```

在[站点适配器](ha-site.md)登记 control、controlSHA256、controlConfig、controlConfigSHA256，targetUnits 与目标写服务组严格一致。交给[切换编排](ha-cutover.md)按同一 attempt 和 fence 启动、检查及撤销，不另行启动第二套控制器。只读排查可执行以下命令。

```sh
python3 -I -B scripts/ha-region-control.py inspect --config /etc/supabase-region/control.json \
  --recovery /secure/isolated --manifest-sha256 "$PIN" --attempt "$ATTEMPT" --fence "$FENCE"
```

arm 以 etcd 事务创建 owner、live 和不可复用的尝试记录，term 为 owner 的创建修订。重复请求只接受同一身份且租约仍在的任期。systemd 瞬态服务每轮重新检查三席及独立证明，成功后用比较事务替换 180 秒租约，轮间间隔 10 秒。inspect 不延长租约。控制器失败时屏蔽并停止目标写服务，ExecStopPost 在服务退出时再次屏蔽。入口主机重启后瞬态服务不会自动启动。

[独立授权机](ha-guard.md#独立复核和撤权)和其他外部权限面必须持续读取 live、owner 及 term，失去租约、读不到多数派或身份不匹配即拒绝写入。仅靠本机 systemd 无法覆盖主机失联、瞬态服务消失或绕过入口的直连写入。业务流量开放前确认独立的持续隔离策略已经生效。

stop 仅撤销匹配的任期，并保留历史，未启动的尝试也可以撤销。租约消失后禁止自动重建同一尝试。保持入口关闭，确认实际写入和隔离状态后再按切换流程处置。已交接的业务不能靠删除 etcd 记录或重新启用旧主来回退。


## 恢复后的自动选主

仅在[同步重建模式](ha-rebuild.md#允许恢复后自动选主)下开启。将 `ha-region-election.py` 与控制器、重建工具部署在同一目录。见证需要在当前项目 etcd 前缀下创建和读取 `election/<attempt>`，授权机需要该键的只读权限。配置、凭据及网络地址必须与原登记保持一致。

1. 常驻 watch 在 A 正常时固定容器 ID、同步回放边界和时间线。A 的 Docker 守护进程必须仍可访问。仅接受同一容器明确进入 exited、无进程、无重启策略且未曾重启。每个容器在首次启动时写入独占启动标记。旧容器和旧卷不得再直接启动。主机失联、引擎不可达或单纯 SQL 超时不足以授权提升。
2. 控制器校验 B、C 的系统标识、时间线、密钥及 WAL 回放。两席均须回放至已核验边界且已收到的 WAL 不得积压。选择回放最靠前者，相同则选择 B。旧主仍运行、时间线分叉、解密密钥不匹配、回放暂停或只剩一份副本时拒绝选主。
3. 独立见证复核旧站防写、原任期和当前租约，用 etcd 条件事务固定唯一候选。选主键的创建修订作为新的 `writerEpoch`，原地域任期保持不变。重试只接受同一候选。选主期间 inspect 只读，不能提升主库。
4. 控制器复查旧主退出和候选边界，再调用 PostgreSQL 17 的 pg_promote。另一席通过重载连接设置改为跟随新主。确认加密同步复制、实际上游、回放边界和旧主持续停机后才报告成功。后续续租同时核对选主记录。授权机和入口独立验证新主身份，未完成应用和路由确认时不得恢复业务写入。

每次恢复只允许一次 A 向 B 或 C 的自动提升。保持两台同步成员后应尽快安排新一轮受控重建补足冗余。再次失去成员、任期过期或候选冲突时停写。切勿用删除见证键、更换候选、强制重启旧主或重用旧尝试绕过保护。此机制不涵盖同机多容器同时失效、宿主机完全失联或绕过 Docker 的独立存储启动。以上场景需先执行外部隔离并基于最新有效写主和恢复点重新规划。
