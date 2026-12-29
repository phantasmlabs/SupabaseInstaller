# 异地种子重建 PostgreSQL 三节点

> 历史记录。原生 HA 实验、离线迁移和区域恢复工具已退出主线，以下旧命令不适用于当前发行包。当前操作见 [V3 手册](k3s-v3.md)。

[重建工具](../../scripts/ha-rebuild.py)读取[区域恢复](ha-region-cluster.md)生成的 `isolated.json` 和 `pgdata/`，另从受信渠道取回原始清单摘要。只在新地域启动一主两从。原种子保留，A 从种子独立启动，B、C 经 TLS 从 A 执行基础备份和流复制。工具复查 PostgreSQL 系统标识、三份 pgsodium 密钥指纹、A 的两个加密流、B/C 的恢复角色和回放位置。

## 准备

- 在隔离的新地域用 Linux 和同一恢复账号执行。准备 Docker CLI、Python 3.10+，保留同目录的 `ha-region-election.py`、`ha-region-cluster.py`、`ha-region.py`、`migrate-ha-postgres.py`、`migrate-ha-storage.py`。所有目录使用绝对路径，恢复目录和凭据目录由执行账号持有、权限 0700。配置和证书不可由其他账号修改，私钥和密码文件权限 0600。所有 Docker 数据盘、复制链路和存储介质应独立加密。执行账号能控制目标 Docker 引擎，需要按管理员保护。
- 先通过独立控制面持续隔离旧站和新站业务入口，禁止外部写入，保留外部隔离代次和尝试编号。工具将二者绑定到本地状态，不能代替站点的真实防写。由[切换编排](ha-cutover.md)经站点适配器调用时不再手工启动另一批次。禁止直接切换域名。
- 使用预配置的 Docker contexts，分别连接新地域三台受信主机，固定 SSH 主机身份或使用双向 TLS，避免依赖交互式口令。所有引擎预装与源端一致的 Supabase PostgreSQL 17 镜像，按完整镜像 ID 固定，需具备 bash、su-exec、pgsodium 和 PG17 命令行工具。源库须已创建具有复制权限的 `ha_repl` 及 `supabase_admin`。仅接受标准表空间。
- 在隔离的新 Swarm 上为本次恢复单独准备 internal、attachable 且启用 encrypted 的 overlay，确认三个引擎可按相同完整网络 ID 查到该网络。不得接入其他租户或任何旧站容器。单机功能测试可使用同一 context 和独立 internal bridge，三个容器仍共享一个故障域。工具不发布宿主机端口。每次新建恢复使用不同的前缀和网络。
- 从独立保管位置恢复原始 `pgsodium_root.key`（64 个十六进制字符，无换行）和匹配当前复制账号的 `pgpass`，密码文件采用 libpq 格式，例如 `restore01-a:5432:replication:ha_repl:<密码>`。在新地域为本次恢复签发专用 `ca.crt`、`A.crt`、`A.key`、`B.crt`、`B.key`、`C.crt` 和 `C.key`，SAN 须包含对应容器名，如 `restore01-a`。所有这些文件放在配置的 credentials 目录。只给获授权的新站应用签发客户端证书，应用还须提供 SCRAM 凭据。未授予客户端证书前不可让业务接入。
- 配置示意如下，`destination` 是已批准的目标 S3 配置摘要，`manifest` 指向此前地域恢复包中的原始清单。使用独立保管的系统标识和密钥摘要。容器名为 prefix 加 `-a`、`-b`、`-c`。

```json
{
  "projectId": "app",
  "autoFailover": false,
  "systemId": "7412345678901234567",
  "manifest": "/encrypted/region-01/manifest.json",
  "destination": "<64位目标配置摘要>",
  "credentials": "/secure/restore01",
  "pgsodiumSHA256": "<64位密钥摘要>",
  "prefix": "restore01",
  "image": "sha256:<64位镜像ID>",
  "network": "<完整网络ID>",
  "contexts": {"A": "recovery-a", "B": "recovery-b", "C": "recovery-c"}
}
```

## 操作及中断

以下命令只适用于已由独立控制面完成隔离的人工恢复。使用站点适配器时应由同一适配器统一执行。

```bash
umask 077
opts=(--config /secure/rebuild.json --recovery /encrypted/isolated-01
      --manifest-sha256 "$PIN" --attempt "$ATTEMPT" --fence "$FENCE")
python3 -I -B scripts/ha-rebuild.py start "${opts[@]}"
python3 -I -B scripts/ha-rebuild.py inspect "${opts[@]}"
```

成功返回 `phase=running`、`primary=A`、`standbys=["B","C"]`、`caughtUp=true` 和抽样的 `replayBoundary`。重建不会继承旧库的自动配置、归档命令、逻辑复制工作进程和 Patroni 连接。每次启动均从新网络和镜像配置重建运行参数。工具不导入旧 DCS。默认采用异步复制，输出只能证明检查时刻的进度。接入长期服务前需另行受控配置新地域控制器、备份、应用和入口，并验证 S3 与签名身份。

重试必须使用相同配置、网络、清单、尝试和隔离代次。基础备份耗时过长时容器可能仍在运行，保持隔离后重试相同的 `start`。工具在恢复目录保留 `.rebuild*` 状态，不覆盖已发起的成员。若传输中断、卷缺失、容器退出或身份异常，保留现场，核实成员和卷状态。仅在交接前、目标仍未对外写入且上层授权取消时执行 `python3 -I -B scripts/ha-rebuild.py stop "${opts[@]}"`。该操作先持久撤销本次启动，再按 C、B、A 停止核实过的容器，保留匿名卷和容器。若容器缺失或无法核实，需由站点独立确认停机，不能将失败视为已停止。重新恢复使用新的隔离目录和目标，禁止复用残留数据。

本地测试 `python3 -I -B scripts/test-ha-rebuild.py` 由区域恢复函数生成文件和回执，Docker 和数据库使用测试替身，未启动真实节点。


## 允许恢复后自动选主

在**首次重建前**设置 `"autoFailover": true`，将配置文件的原始摘要同步登记到[地域控制器及见证](ha-region-control.md#恢复后的自动选主)、授权机与应用配置。为 B、C 的 pgpass 准备三台数据库的专用复制凭据及对应主机名。例如同时覆盖 `restore01-a`、`restore01-b`、`restore01-c`。三台主机均须能通过自己的 DNS 名称验证 TLS。启用后，A 同时等待 B、C 同步回放，发生接管后新主等待其余一台同步回放。减少副本或复制中断会阻塞提交。禁止客户端重写同步提交策略，禁止外部程序直接启动旧数据卷。

检查结果中的 `writerEpoch` 为字符串，初始为 `"0"`。A 的旧容器已确认退出、接管尚未完成时，inspect 可能返回 `phase=electing`、`primary=null`、`caughtUp=false`。此时必须保持写入口关闭。成功接管后返回 `phase=running`、新主席位、一个剩余从库、`fenced=["A"]` 和新的 `writerEpoch`。不要使用 start 重新创建旧席位。必须保留恢复目录下的 .writer-baseline 和 .writer-election，以及全部容器、挂载卷和见证记录。
