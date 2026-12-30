# 独立电源和存储见证

> 旧实验的安装流程已退役，本页仅保留存量系统的识别与核对信息。V3 项目请使用 [K3s 操作手册](k3s-v3.md)。

旧见证依赖[独立管理服务](ha-management.md)和持久化任期记录。保留原有密钥、身份、登记材料及状态，由原维护流程核对，不要用新建空目录替代。

## 为下一任期生成见证登记

原安装与更新工具已退出交付。已有部署应核对签名交接档案、[管理目标](ha-management.md#跨任期更新管理目标)和任期。缺少原始材料时保持阻断，不得自行签发替代证明。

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
