# 接入实验节点并在指定主机上部署单机 Server

2026-12-13 · P1 预览 · [Ubuntu 安装](install.md) · [实施路线图](../superpowers/plans/2026-12-12-supabase-deployment-modes-ha-dr-roadmap.md)

**已有 Server 和普通创建向导继续使用本机。** 新 Agent 默认只接受探测。节点管理员显式启用 `--runtime` 后，Manager 管理员可通过专用命令在该节点新建单机 Server。每个 Server 的数据库、容器和文件仍在一台主机上。`deployment.mode=ha` 仍被拒绝，未开启副本、迁移或故障切换。独立 Ubuntu 主机的验收进展见[验证记录](../superpowers/specs/2026-12-13-node-runtime-validation.md)。

## 1. 确定安装方式

| 场景 | 操作 |
| --- | --- |
| 首次单机安装 | 沿用 [Ubuntu 安装命令](install.md)，可显式添加 `--mode standalone` |
| 首次安装实验管理端 | 在同一安装命令中添加 `--mode cluster` |
| 已有单机增加节点管理 | 重跑原安装命令并添加 `--mode cluster --force`。核对其余参数，`--force` 同样会替换有冲突的非密钥设置 |
| 常规升级 | 省略 `--mode`，保留已保存的模式。旧版环境文件没有模式时按单机处理 |

Manager 模式写入 `deploy/.env` 的 `MANAGER_MODE`。仅集群模式注册节点 API 和启动心跳。两种模式的 Manager 主机都沿用本机 Provisioner 与 Nginx Agent，无需增加容器或开放额外的 Manager 端口。

开始前请核对以下条件。

- 管理端已创建管理员。为 Manager 单独配置受信任的 HTTPS 入口，转发到 Manager 的 8080 端口，并使 `PUBLIC_ORIGIN` 与管理地址一致。项目域名的 Nginx Agent 不会自动配置此入口。不要直接把 HTTP 端口当作注册地址。代理应禁用注册请求体与响应体日志。
- 节点使用 Linux Docker Engine、本机 Unix Socket 和稳定的私网地址。Manager 容器须能直连该地址。防火墙仅允许管理端来源访问 Agent 端口，例如 `9443`。节点须能通过 HTTPS 访问 Manager。两端校准时间。
- 安装脚本使用宿主机网络，建议选择 1024 以上的空闲 TCP 端口。支持规范形式的 IPv4 私网地址和 IPv6 ULA，例如 `[fd00::2]:9443`。节点 ID 和故障域使用小写字母、数字、下划线或连字符，首位为字母或数字，最长 63 字符。`local` 保留给本机。
- 节点与管理端使用同一版本的代码。管理员命令行工具使用 Python 3.9+ 标准库。请从有交互终端的受信任机器执行。

## 2. 在节点生成身份

在节点仓库根目录执行以下命令。默认构建本地 Provisioner 镜像，也可在各步骤使用相同的 `--image` 指定可信的预构建镜像。

```sh
sudo ./scripts/install-supabase-node.sh prepare \
  --id node-a --address 10.20.0.11:9443
```

输出只含节点 ID、地址和证书的 SHA-256 指纹。通过可信通道核对这些字段。私钥保存在 `/var/lib/supabase-manager-node`，目录权限为 `0700`，文件权限为 `0600`。重复执行会复用尚未注册的密钥。请勿在多台主机间复制状态目录。

## 3. 在管理端签发一次性邀请

以下示例在管理员终端定义一个便于重复使用的命令。按实际情况修改地址和用户名。自签私有 CA 可在 `--username` 前增加 `--ca-file /path/to/ca.pem`。

```sh
manage_supabase_nodes() {
  ./scripts/manage-supabase-nodes.py --manager https://manager.example.com --username admin "$@"
}

printf "Enter the agent fingerprint\n"
read -r fingerprint
manage_supabase_nodes invite --id node-a --address 10.20.0.11:9443 \
  --failure-domain zone-a --fingerprint "$fingerprint"
```

工具会提示输入管理员密码，使用现有会话和 CSRF 校验。标准输出仅显示一次性邀请，代次与截止时间写入标准错误。邀请有效期 10 分钟，Manager 仅保存摘要。不要把邀请放在命令参数、环境变量、工单或共享日志中。

## 4. 在节点加入，然后验证

```sh
sudo ./scripts/install-supabase-node.sh join --manager https://manager.example.com
```

在隐藏输入提示下粘贴邀请。也可从权限为 `0600` 的临时文件重定向标准输入。使用私有 CA 时增加 `--ca-file /path/to/ca.pem`。脚本校验 Manager 的 HTTPS 证书，不跟随跳转。邀请绑定节点 ID、代次、证书指纹和私网地址，节点还须用对应私钥签名。注册完成后，Manager 和 Agent 使用每节点独立的 TLS 1.3 双向证书。Manager 的客户端凭据使用现有主密钥加密，绑定节点和代次。

默认的 Agent 服务容器挂载节点的 Docker Socket 和只读项目目录，只开放心跳、主机资源和端口检查。Docker Socket 具有宿主机级权限，只读挂载本身无法限制 Docker API 的写操作。仅在专用主机上运行受信任镜像。

在管理员终端确认节点状态。首次代次为 `1`，轮换后以 `list` 返回值为准。

```sh
manage_supabase_nodes list
manage_supabase_nodes heartbeat --id node-a --generation 1
manage_supabase_nodes resources --id node-a --generation 1
manage_supabase_nodes port --id node-a --generation 1 --port 8100
```

- `state=active` 表示注册成功。`online=true` 还要求最近 45 秒内有成功心跳。正常轮询间隔为 15 秒，每次探测限时 3 秒。在线和离线节点分开轮询。列表读取本地快照，`lastSeen` 使用 Manager 时间，`collectedAt` 使用采样端时间。
- 端口查询只接受 Manager 的 `PORT_RANGE_START` 到 `PORT_RANGE_END`，默认 8000–8999。探测同时检查 Docker 发布端口和宿主机监听状态，不预留端口。连接失败时返回错误，不会改查本机。
- `GET /api/host/resources` 保持本机语义。远端磁盘统计使用节点的 `--project-root`，默认 `/opt/supabase-manager/projects`。如需自定义，在 `join` 时传入。重复 `start` 会沿用现有容器的目录。删除容器后再次启动需重传自定义路径、状态目录和镜像参数。

## 5. 可选，在节点上启用项目管理

仅做资源盘点时跳过本节。要安装项目，在已注册的节点上执行以下命令。首次 `join` 也可增加相同参数。

```sh
sudo ./scripts/install-supabase-node.sh start --runtime --runtime-profile compact
```

- Agent 会以相同绝对路径读写宿主机项目目录，默认采用 `compact` 资源配置，可显式选择 `upstream`。已有容器的 `start` 和 `join` 沿用省略的设置。升级旧版节点时先构建支持项目管理的镜像，或显式指定相应的 `--image`。同一安装不要更换项目根目录。
- 项目目录位于 `<project-root>/.node-<节点 ID>/remote-<摘要>`。摘要由节点 ID、项目 ID 和 slug 派生。保留该节点目录下的 `.node-bindings` 归属与删除记录，避免重新使用已删除项目的身份。不要手工改名、合并或复用其他节点的目录。
- 默认由管理员在**项目所在节点**配置 DNS、HTTPS、反向代理和 Studio 访问控制。API 网关绑定该机的 `127.0.0.1`。不要把项目反代指向 Manager 主机的同号端口。
- 如需托管 HTTPS，在该节点配置 Nginx、证书和[宿主机代理](../../scripts/install-nginx-proxy-agent.sh)。代理使用本机套接字 `/run/supabase-manager/nginx-proxy-agent.sock`。为每个节点独立生成令牌，传给宿主机代理安装脚本的配置文件只需含 `NGINX_PROXY_TOKEN=...`。再将同一令牌的纯值单独保存为 root 所有、权限 `0600` 的单行文件，放在项目目录和 Agent 状态目录之外。不要复制管理端的 `.env` 或主密钥。

```sh
sudo ./scripts/install-supabase-node.sh start --runtime \
  --nginx-token-file /etc/supabase-manager/node-nginx-token
```

使用 `start --read-only` 可退回探测模式。`stop` 只移除 Agent 容器。两者均不会关闭已经安装的项目，也不会清除数据，但会中断远端管理。移除容器后再次启动需重新传入 `--runtime` 和自定义参数。

## 6. 从管理端创建远端单机 Server

在管理员终端刷新心跳并运行 `list`。确认目标是 `active`、`online=true`，且能力包含 `projects.runtime`。上传证书还需 `managed.tls` 及运行正常的 Nginx 代理。用实际代次替换示例中的 `1`。

```sh
manage_supabase_nodes heartbeat --id node-a --generation 1
manage_supabase_nodes list
draft_dir=$(mktemp -d)
install -m 600 docs/examples/node-standalone.json "$draft_dir/bee.json"
```

编辑[示例草稿](../examples/node-standalone.json)的私有副本，填写 `name`、全局唯一的 `slug` 和 `configuration.general.siteUrl`。例如 `bee` 和 `https://example.com` 生成 `bee.example.com`。草稿使用轻量服务组合，端口由 Manager 在目标节点分配。文件必须是单一硬链接的普通文件，权限 `0600`，上限 2 MiB。不要把实际凭据写入仓库。

```sh
manage_supabase_nodes create --id node-a --generation 1 --draft "$draft_dir/bee.json"
manage_supabase_nodes projects --id node-a
```

`create` 返回 `projectId` 和 `operationId` 表示安装已入队。请在 Manager 中查看安装结果，再检查域名和 HTTPS。`projects` 仅列出归属该节点的项目 ID 和 slug。配置、生命周期、Auth Admin、Functions、日志、工作区清理和删除仍使用原项目入口，由 Manager 按已保存的归属转发。

| 管理员 API | 行为 |
| --- | --- |
| `POST /api/projects` | 保留普通向导和旧客户端的本机语义 |
| `POST /api/nodes/{id}/projects?generation=1` | 在指定节点创建单机项目。支持 JSON 和现有 TLS 表单，CLI 仅提交 JSON |
| `GET /api/nodes/{id}/projects` | 按节点查询已保存的归属，断连时也可查 |

节点专用接口仅在 `cluster` 模式开放，需要现有管理员会话，写入还需同源及 CSRF 校验。草稿不能指定节点、地址或代次。项目列表使用已保存的远端健康状态，心跳过期时显示未知。项目详情会在限定时间内向目标 Agent 查验。

## 7. 轮换、故障恢复和撤销

证书有效期一年。到期前在节点再次执行 `prepare`，保持 ID 和地址一致，取得新指纹。向管理端提交当前代次和新指纹。

```sh
printf "Enter the new agent fingerprint\n"
read -r fingerprint
manage_supabase_nodes rotate --id node-a --generation 1 --fingerprint "$fingerprint"
```

**轮换会立即停用 Manager 中的旧凭据。** 节点将在重新执行 `join` 并启动后恢复在线。重新签发会递增代次，旧邀请、旧探针和迟到的响应均不能激活新代次。

计划轮换前，先确认项目没有进行中的操作，保留原有节点身份、主机和数据路径。旧任务无法改投新代次或本机。断连或轮换前 Agent 可能已执行命令，拒收迟到的结果无法撤销这些操作。遇到超时先核对原节点的容器、项目数据和任务状态，再决定是否重试，尤其要核实删除与密钥轮换的结果。

| 情况 | 恢复步骤 |
| --- | --- |
| 邀请过期、丢失或注册响应在落盘前中断 | 执行 `list` 获取当前代次，重复 `prepare` 核对待注册指纹，然后 `rotate` 并使用新邀请 `join` |
| 注册已落盘，地址冲突或容器启动失败 | 查看 `sudo docker logs supabase-manager-node`，修复主机地址、端口或挂载问题，再执行 `sudo ./scripts/install-supabase-node.sh start`，无需重用已消费的邀请 |
| 节点在线但项目目录和本地归属记录都消失 | 停止重试并检查原磁盘和挂载路径。Manager 保存过首次部署成功记录后，会拒绝在空目录重新初始化，也会保留项目记录。恢复原工作区及 `.node-bindings` 后再核验服务 |
| 地址或故障域发生变化 | 撤销旧身份，使用新 ID 和独立状态目录重新接入。轮换保留原有地址和故障域 |
| 节点断连 | 检查私网路由、防火墙、证书有效期与系统时间。确认另一节点的心跳和本机 Server 仍正常 |

撤销分两步。先在管理端执行 `manage_supabase_nodes revoke --id node-a --generation 2`，将示例代次替换为当前值。再在对应节点执行 `sudo ./scripts/install-supabase-node.sh stop`。如果怀疑私钥泄露，立即隔离节点网络。管理端撤销会删除已保存的客户端凭据，无法远程抹除离线主机上运行中的信任配置。停机后若需复用 ID，执行完整的轮换和加入流程。

计划撤销或切回单机前，先用 `projects --id` 核对归属并安排远端项目的后续管理。更换 ID 或重新注册一台空主机不会接管原有数据。确认不再需要远端管理后，撤销节点并停止各 Agent，重跑原 Manager 安装命令并添加 `--mode standalone --force`。切换保留历史数据，远端项目无法在本机执行。
