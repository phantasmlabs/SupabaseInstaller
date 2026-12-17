# 只读电源与存储管理服务

在能直接验证旧主和卷状态的受信 Linux 管理主机上安装 `ha-management`。该进程与[独立见证](ha-witness.md)使用双向 TLS。只有预先登记的见证客户端可查询本任期绑定的一台主机和一个卷。服务只执行只读查询，断电、禁止重启和存储隔离须由独立设施完成。证据缺失、任期不匹配或设备查询超时时，见证不能据此签发接管证明。

## 安装顺序

1. 在可信 Linux 构建机上编译与管理主机架构匹配的二进制，将其与安装脚本带到管理主机。首次执行 `prepare` 创建无登录权限的服务账号 `supabase-ha-management` 和 root 管理的程序目录。
2. 按[设备适配说明](ha-device.md)部署 `/opt/supabase-ha-management/device`。该文件必须由 root 持有，权限 0755 或 0555，父目录只允许 root 修改。通过最小范围的只读权限提供设备证据。不要将服务账号加入 Docker、虚拟化管理或数据库用户组。安装脚本不会改动虚拟机和数据库卷。
3. 预置下表列出的四个文件，再执行 `install`。源目录须为 root 持有的 0700 绝对路径，文件须为 root 持有的 0600 普通文件，不允许链接、子目录或多余文件。

```bash
go build -o ha-management ./apps/provisioner/cmd/ha-management
sudo ./scripts/install-ha-management.sh prepare
# 完成设备适配和登记材料配置后继续
sudo ./scripts/install-ha-management.sh install \
  --binary "$PWD/ha-management" --config-dir /root/management-enrollment
sudo systemctl status supabase-ha-management.service
sudo journalctl -u supabase-ha-management.service
```

| 文件 | 内容 |
| --- | --- |
| `management.json` | 本次登记的监听地址、见证指纹、有效期和目标 |
| `management-server.crt` | 服务端叶证书及所需中间证书，证书名称与见证的 `management.serverName` 一致 |
| `management-server.key` | 匹配的服务端私钥 |
| `management-client-ca.crt` | 签发见证 `management-client.crt` 的一张 PEM 根证书 |

`management.json` 仅接受以下字段，注意大小写。保留原始整数精度，不要经浮点数中转。

| 字段 | 设置 |
| --- | --- |
| `address` | 管理主机私网 IPv4 和端口，例如 `10.20.0.5:8443`。端口不低于 1024，避开 5432，仅向见证主机开放。见证的 `management.address` 使用相同值 |
| `clientSHA256` | 见证 `management-client.crt` 叶证书 DER 的 SHA-256 小写十六进制摘要。反方向在见证的 `management.peerSHA256` 填入本服务 `management-server.crt` 叶证书摘要 |
| `expiresAt` | RFC3339 时间，须处于服务端证书和客户端根证书有效期内 |
| `target` | 与见证 `witness.json` 的 `target` 完全一致。包括不可变的 `Host`、`Volume` 及 `Previous`。后者包含 `Scope`、`SystemID`、`Seat`、`Cluster`、`Revision`、`Lease`、`Timeline` |

在证书所在目录核对指纹，只传递摘要和相应公钥材料。见证客户端私钥只保留在见证端。

```bash
openssl x509 -in management-client.crt -outform DER | openssl dgst -sha256
openssl x509 -in management-server.crt -outform DER | openssl dgst -sha256
```

## 使用和更新

安装器在替换现有服务前，以专用账号执行离线检查。检查涵盖登记材料及设备程序文件，期间不会向设备发起查询。systemd 收到就绪通知仅表示服务已监听。实际验收还须验证[管理 API](ha-witness.md#只读管理-api)双向认证、真实断电与锁状态、离线 WAL 读取、锁变化后停止签名。不要在当前生产主库上测试故障。

服务每次调用固定设备程序，参数仅为 `power-state` 或 `final-wal`。标准输入和输出分别为管理 API 的请求与响应 JSON。只接受当前目标和本次随机数，设备程序或配置发生变化时重新安装。新服务启动失败会停用该单元，须先核实目标与任期再重试。

换主后先按[跨任期重新登记](ha-preflight.md#跨任期重新登记)确认新主已脱离旧证明续签，再为新主及新卷更新设备配置和登记材料，重新执行 `install` 并同步见证。停用命令为 `sudo ./scripts/install-ha-management.sh stop`。停用会中断依赖它的签名续期，保留设备配置和已部署文件。

本地可运行 `bash scripts/test-install-ha-management.sh --binary`。该检查在无网络、无主机挂载的 Ubuntu 容器中运行 Linux 服务，模拟 systemd，使用临时证书和独立回环端口，未连接真实电源或存储设备。

用 `bash scripts/test-ha-management-wire.sh` 在隔离 Docker 网络中联调实际见证客户端和管理服务。测试以非特权账号执行，设备由固定程序模拟。覆盖锁 ID、错误租约拒绝，以及超过 JavaScript 安全整数范围的 WAL 位置传输。

## 跨任期更新管理目标

以 A→B 为例。先在独立见证机[生成见证登记](ha-witness.md#为下一任期生成见证登记)。在管理机准备同一份签名交接档案、从独立设备清单核实的 B 计划和新生成的见证配置。使用 root 所有、权限 0600 的单链接普通文件和绝对路径。只传递 JSON 文件，保留各自的私钥。

```sh
sudo ./scripts/install-ha-management.sh prepare-next-term \
  --ha-handoff /root/a-to-b.json --plan /root/b-plan.json \
  --witness /root/witness-next/witness.json --ha-output-dir /root/management-next
```

命令从已安装的版本读取原登记，验证原任期、交接签名、同步策略、主机、卷、见证计划及管理服务端证书。仅更新 `management.json` 的 `target`，保留地址、客户端证书指纹和有效期。省略输出目录时输出到标准输出。生成不会检查设备实时状态或修改硬件策略。

在 B 已完成本机写主确认、写入口不再依赖 A 的见证续签后，核对设备适配器已能按 B 的不可变 ID 查询状态。启用时使用生成时的同一组输入，安装器会从旧登记重新计算目标并预检。

```sh
sudo ./scripts/install-ha-management.sh activate-next-term \
  --ha-handoff /root/a-to-b.json --plan /root/b-plan.json \
  --witness /root/witness-next/witness.json --confirm-writer-recovered
sudo systemctl is-active supabase-ha-management.service
```

核对生效配置与生成文件一致，再把已核对的 `management.json` 副本交给见证机。若输入发生变化，先重新生成并核对。预检失败保留原服务。若服务切换后启动失败，先检查实际安装版本、日志和目标，禁止绕过检查或重放旧任期。
