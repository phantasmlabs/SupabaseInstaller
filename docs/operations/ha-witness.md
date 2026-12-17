# 独立电源和存储见证

在独立于三个数据库节点的 Linux systemd 管理主机上部署一个见证进程。控制器和两台采样服务的隔离请求由同一个 `PowerWitness` 串行核验。见证只读取管理面的实时证据，断电、持续禁止重启、卷排他隔离和离线 WAL 读取能力均须由受信管理面提供。没有可信设备证据时保持停写。

先部署[只读管理服务](ha-management.md)并绑定本任期的主机和数据卷。使用 KVM 专用实验环境时，先核对[设备适配前提](ha-device.md)。

## 安装与停止

在可信 Linux 构建环境编译，将对应架构的二进制、安装脚本和预置材料带到管理主机。安装源目录必须由 root 持有、权限 0700，仅包含以下 0600 普通文件。不要放入链接、子目录或备份文件。

```bash
go build -o ha-witness ./apps/provisioner/cmd/ha-witness
sudo ./scripts/install-ha-witness.sh install --binary "$PWD/ha-witness" --config-dir /root/witness-enrollment
sudo systemctl status supabase-ha-witness.service
sudo journalctl -u supabase-ha-witness.service
```

安装脚本为专用账号准备目录，执行离线预检后部署。预检只检查本地材料和任期历史。systemd 收到 `READY=1` 表示所有配置端口均已绑定。还需确认私网连通性、管理 API 和 etcd 可达，并按[分布式接管实验](ha-preflight.md#分布式接管实验)核对控制器和采样服务日志。

需要停用时执行 `sudo ./scripts/install-ha-witness.sh stop`。停止会中断隔离证明续签。首次成功核验后，进程会在签名发出前将任期使用记录同步落盘。正在运行的同一进程可以持续核验原有的隔离锁和最终 WAL。进程重启后无法证明锁在中断期间的连续性，因而拒绝重新启用已使用的同一任期。保留 `/var/lib/supabase-ha-witness`，禁止删除记录或启动无历史的第二实例。核对实际主库、新任期和隔离状态后，使用新主机及卷的不可变 ID、新租约和匹配的节点信任材料重新执行安装。先确认当前写入口不再依赖原见证，否则更换见证会停写。

## 为下一任期生成见证登记

仅在已安装支持该命令的见证版本、旧登记尚未过期且旧任期已有签发记录时使用。以 A→B 为例，安全取得 B 保存的完整签名交接档案。另从可信部署清单、设备管理面和各客户端证书准备 `/root/b-plan.json`。两份文件必须是 root 所有、权限 0600 的单链接普通文件。不要从待验签档案中提取公钥当作信任依据。

| 计划字段 | 独立核对的值 |
| --- | --- |
| `grantKey` | 控制器授权签名公钥，32 字节标准 Base64 编码，与见证密钥分离 |
| `manifest`、`generation`、`strict` | 部署清单 SHA-256、节点代次、严格同步布尔值。异步须显式写 `false` |
| `seat`、`host`、`volume` | B 席位名、实际主机和数据卷的不可变 ID，不能沿用 A 的硬件映射 |
| `peers` | 与下表相同的客户端登记数组。按实际拓扑列出控制器、两席采样以及可选替代席的独立地址和指纹 |

```sh
sudo ./scripts/install-ha-witness.sh prepare-next-term \
  --ha-handoff /root/a-to-b.json --plan /root/b-plan.json \
  --ha-output-dir /root/witness-next
```

新目录中仅生成 `witness.json`，省略目录时输出到标准输出。命令校验签名、旧任期使用记录和新任期未使用状态，保留管理端点、DCS、见证身份和到期时间。它不会访问硬件、执行隔离、修改签发记录或重启服务。

独立确认 B 的实时主租约和硬件映射。确保 B 的本机写入口已经脱离原见证续签，再按[跨任期更新管理目标](ha-management.md#跨任期更新管理目标)生成并启用管理配置。核对管理服务已就绪，把生效的 `management.json` 副本以 root 所有、0600 权限单独放在见证机。执行以下命令启用新任期。

```sh
sudo ./scripts/install-ha-witness.sh activate-next-term \
  --ha-handoff /root/a-to-b.json --plan /root/b-plan.json \
  --management /root/management-next/management.json --confirm-writer-recovered
sudo systemctl is-active supabase-ha-witness.service
```

安装器在替换服务之前复核历史签名、已用任期、硬件目标、管理地址、管理配置有效期和见证客户端证书指纹。这里校验的是本机收到的管理配置副本，管理服务连通性和设备实际隔离状态仍需独立核验。保留原签发历史目录，禁止通过删除记录重新启用旧任期。

## 预置文件

- `witness.json` 的字段见下表。严格区分大小写，整数使用原始十进制数字，避免经浮点数中转。
- `witness.key` 为标准 Base64 编码的 32 字节 Ed25519 种子。与控制器授权签名密钥分开保管。
- `fence-server.crt`、`fence-server.key`、`fence-client-ca.crt` 用于接收节点请求。
- `management-client.crt`、`management-client.key`、`management-server-ca.crt` 用于只读管理 API。
- `dcs-client.crt`、`dcs-client.key`、`dcs-server-ca.crt` 用于读取 etcd 任期历史。每个 CA 文件只含一张 PEM 根证书。

| 字段 | 内容 |
| --- | --- |
| `target` | 包含 `Host`、`Volume`、`Previous`。前两者为受管主机和数据卷不可变 ID。后者为旧主任期，含 `Scope`、`SystemID`、`Seat`、`Cluster`、`Revision`、`Lease`、`Timeline`，与节点接管配置完全一致 |
| `expiresAt` | RFC3339 过期时间，不能超出证书有效期 |
| `witness` | 与种子匹配的 32 字节公钥，标准 Base64，分发到各节点 |
| `dcsMember`、`dcsHosts` | 首选成员名和成员私网 IPv4 映射。三个键为 `dcs-a`、`dcs-b`、`dcs-c`，地址互异，TLS 端口 2379 |
| `management` | 包含 `address`（私网 IPv4 和端口）、`serverName`（证书名称）及 `peerSHA256`（服务器叶证书 DER 的小写十六进制 SHA-256） |
| `peers` | 每个独立客户端身份一项，共一至四项（控制器、两个采样端和替代节点）。每项的 `address` 指定见证机监听地址，`peerSHA256` 指定该节点的 fence 客户端叶证书摘要。地址和指纹各自唯一。节点配置中对应的 `fence` 端点填写该监听地址、见证证书名称和见证服务器叶证书摘要 |

## 只读管理 API

使用 TLS 1.3 双向认证，禁用重定向和缓存。每次核验依次读电源状态、最终 WAL、再读电源状态，同时复核 etcd 任期历史。管理面必须认证见证客户端、对目标授权并重新读取真实设备。禁止仅回显请求、使用历史采样值或以备库回放位置推断最终 WAL。

两个请求均为 HTTP POST，JSON 包含 `Nonce`（每次独立随机字符串）、`Target`（同上表的 target 对象）、`HoldID`（第一次查询状态时为空字符串，读取 WAL 时为已取得的锁 ID）。成功响应为 HTTP 200、最多 16 KiB 的 JSON，顶层仅含原样返回的 `Nonce` 和 `Result`。读取失败返回非 200 状态。

| 路径 | Result 字段 |
| --- | --- |
| `/internal/v1/ha/power-state` | `Target`、`HoldID`、`Off`、`RestartBlocked`、`VolumeFenced`。后面三项均须为布尔真值。锁 ID 必须唯一标识未中断的隔离锁，重新锁定必须换 ID |
| `/internal/v1/ha/final-wal` | `Target`、`HoldID`、`Timeline`、`LSN`。同一锁下从已隔离的数据卷取得旧时间线上的最终持久化 WAL 位置，LSN 为非零无符号 64 位整数 |
