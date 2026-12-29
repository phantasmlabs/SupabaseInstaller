# AWS 专用地域的独立写权限控制

> 历史记录。原生 HA 实验、离线迁移和区域恢复工具已退出主线，以下旧命令不适用于当前发行包。当前操作见 [V3 手册](k3s-v3.md)。

[ha-guard.py](../../scripts/ha-guard.py) 对接[入口](ha-site.md)、[区域应用](ha-region-apps.md)和[见证](ha-region-control.md)。只支持 `region`。普通双向迁移仍需保留旧写主用于复制，必须使用普通迁移的授权程序。

## 适用边界

- 独立 Linux 授权机使用持久磁盘，单实例、单项目独占。旧站所有数据库、任务和应用写进程位于显式登记的同一 AWS 账号和源地域的专用 EBS EC2 实例。禁止自动扩缩、替代实例、自动开机、共享宿主与实例存储。现场须预先通过独立组织权限禁止任何原站身份启动、重建、绕过或撤销隔离。EC2 控制面不可用时操作中止，不能把失联当作已停机。
- 使用 AWS 商用分区和两个项目独占的 S3 IAM 用户，分别是新旧站的唯一对象写入主体。不得依赖会话凭据、可扮演角色、RO 与 RW 共用凭据、跨账号写入或旁路身份。旧用户只能写旧桶，新用户只能写新桶，禁止自行修改权限。新桶仅由已完成隔离恢复的凭据写入，恢复后先撤销该写权限。目标应用部署到隔离网络，期间只有授权程序可访问，业务写服务和入口保持关闭。
- `acquire` **会实际修改两端 IAM 用户策略并停掉登记的全部源 EC2 实例**。确认维护窗口、项目、计划和完整资产清单后才启用。两个 IAM 用户设置 `SupabaseProject=<项目 ID>` 标签，旧实例同时设置此标签和 `SupabaseFencePlan=<计划 SHA-256>`。程序将专用用户限制为 S3 读取，复查内联策略和 IAM 策略模拟，等待源实例达到 stopped 并重新读取。IAM 模拟无法代替资源策略审查，部署方须保证不存在其他写入通路。禁止复用既有同名内联策略 `SupabaseHARegionReadOnly`。
- 准备独立授权机身份。允许 STS GetCallerIdentity、EC2 DescribeInstances 和针对登记源实例的 StopInstances、IAM GetUser、ListAccessKeys、GetUserPolicy、PutUserPolicy、SimulatePrincipalPolicy，仅对目标用户允许 DeleteUserPolicy。另为授权机配置目标桶只读权限和只在新站有效的 Docker contexts。不得给源站启动权限。授权机需有能力读取独立备份清单、签名材料和 pgsodium 密钥，并经受信 Docker context 部署、检查、停止新站应用。

## 安装与绑定

使用 Python 3.10+、boto3、Docker CLI 和 Compose 插件。将同一受信版本的 `ha-region-control.py`、`ha-guard.py`、`ha-region-apps.py`、`migrate-ha-storage.py` 放在 `/usr/local/lib/supabase-ha/`，代码由 root 管理，禁止其他用户修改。为独立专用账号准备 `/etc/supabase-ha-guard` 和 `/var/lib/supabase-ha-guard`，账号持有且权限 0700。配置、凭据、清单及应用发布文件使用该账号持有的独立 0600 文件和绝对路径。程序只保留固定 PATH、账号 HOME 及 LC_ALL，AWS 与 Docker 读取账号下的默认配置。

入口和见证必须使用不同 SSH 密钥，各自固定授权机主机公钥。分别在专用账号 authorized_keys 配置强制命令，禁止其他 SSH 登录路径、转发和交互终端。入口使用 `restrict,command="/usr/bin/python3 -I -B /usr/local/lib/supabase-ha/ha-guard.py"`，见证只使用 `restrict,command="/usr/bin/python3 -I -B /usr/local/lib/supabase-ha/ha-guard.py --proof"`。入口配置 guardPeer，见证配置 proofSSH。授权机不可与入口、见证或任一地域共用故障域。

将以下配置保存为 `/etc/supabase-ha-guard/<plan>.json`。独立核对 [plan 摘要](ha-cutover.md#适配程序接口)，以真实值替换全部示例。`identity.clone` 是入口机上的恢复路径标识，manifestFile 是授权机上同一原始区域清单的副本。其余摘要按原始文件字节计算。control 与见证登记一致，rebuildSHA256 以见证配置为准。应用配置里的 S3 地址必须为 `https://s3.<region>.amazonaws.com`。targetObjectARN 取目标桶和租户下的 guard 路径，仅用于模拟权限，不创建探针对象。

```json
{
  "identity": {
    "direction": "region", "projectId": "app", "systemId": "7412345678901234567",
    "origin": "https://api.example.org", "plan": "<计划摘要>", "clone": "/secure/candidate",
    "manifest": "<区域清单摘要>", "catalog": "<目录摘要>", "objects": 2,
    "destination": "<目标 S3 配置摘要>", "signingSHA256": "<签名摘要>", "pgsodiumSHA256": "<根密钥摘要>"
  },
  "control": {"controller": "new-controller", "witness": "independent", "clusterId": "456", "rebuildSHA256": "<见证登记摘要>"},
  "lease": {"endpoint":"https://etcd-new.internal:2379","ca":"/secure/etcd-ca.pem","cert":"/secure/reader.pem","key":"/secure/reader.key"},
  "awsRegion": "us-east-1", "account": "123456789012",
  "sourceInstances": ["i-0123456789abcdef0"],
  "sourceUser": "old-app", "sourceUserId": "<旧 IAM UserId>",
  "targetUser": "new-app", "targetUserId": "<新 IAM UserId>",
  "sourceObjectARN": "arn:aws:s3:::old-bucket/<tenant>/guard",
  "targetObjectARN": "arn:aws:s3:::new-bucket/<tenant>/guard",
  "manifestFile": "/secure/manifest.json", "pgsodiumFile": "/secure/pgsodium_root.key",
  "signingFile": "/secure/signing", "appsConfig": "/secure/apps.json",
  "appsConfigSHA256": "<应用配置摘要>", "appsSHA256": "<ha-region-apps.py 摘要>"
}
```

## 执行和恢复

按切换工具 stage / commit 操作。每个项目只接受一个已登记尝试，持久化绑定配置、尝试、隔离代次和挑战值。见证读取独立连接并实时检查旧实例与 IAM。启动前、应用就绪和首次授予写权限前核对 S3 对象内容、数据库系统标识和 Storage 目录。切换意图落盘后只允许向前恢复。只解除目标用户写限制，源站继续隔离。激活后检查实际应用、数据库和桶可达性，不再要求与备份时的可变数据相同。

失败时保持关闭，检查受信资产、权限模拟和网络，IAM 传播期间可以同一计划重试。中止不会恢复旧站或清除权限限制。禁止删除或回滚授权状态；下一次独立恢复需要离线核准和重新登记，当前工具不自动回收授权。命令超时前须可完成全部校验，大对象集合可能超时。持续运行控制器与入口监视器，任何证明丢失立即排查。

本地使用 `python3 -I -B scripts/test-ha-guard.py` 检查真实 SQLite 状态、证明绑定、拒绝重放、失败恢复和云接口调用。AWS、Docker 与站点动作使用替身。


## 独立复核和撤权

使用 [地域角色安装](ha-delivery.md#地域角色安装)部署 guard。为授权机创建独立的 etcd 只读 mTLS 身份，仅允许读取新地域对应项目的 owner 和 live，开启自动选主时还需读取 election/<attempt>，禁止写入和续租。通过 `lease` 指定固定 HTTPS 端点、CA、客户端证书和密钥，集群 ID 取 control.clusterId。见证保留单独的写入身份。授权机在授予目标权限前后用只读事务比较 owner、live 与本次登记身份，并核对创建修订与入口传来的 term。

授权机上使用专用账号 `supabase-guard`，将 `app` 替换为计划中的 projectId。先启用 `systemctl enable --now supabase-ha-guard@app.timer`，再执行接管。该计时器在一次检查结束约 15 秒后再次检查，不依赖入口机。失去任期、无法确认原站停机或旧用户的写限制时，进入 revoking，尝试恢复目标 S3 用户的只读限制并停止应用，成功后记录 revoked。被撤销的尝试不能重新授予写权限。排查日志使用 `journalctl -u supabase-ha-guard@app.service`。发现撤销时必须核实两端实际权限、容器状态及最新数据边界，保留状态库，不能删除记录重用旧计划。

轮询存在检测窗口，IAM 生效也会延迟。授权机宕机、凭据或配置丢失、云 API 失败会妨碍实际撤权，需要独立告警和外部隔离措施。该机制不能替代数据库端逐次写入校验。
