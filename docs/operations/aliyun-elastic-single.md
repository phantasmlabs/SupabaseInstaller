# 阿里云单机弹性应用安装

适用目标是从一台 Ubuntu 主机开始，先弹性运行私有 REST 和 Functions。默认不创建 ECS。单节点仍有整机故障风险。已存在手工管理的 K3s 集群请直接使用下文的应用安装，不要运行 bootstrap。

## 新主机

已有数据库时，准备 PostgreSQL 项目的三个私密文件 PGRST_DB_URI、PGRST_JWT_SECRET、pg-ca.crt。目录由 root 独占，文件 root 持有且权限 0600，前两项不要带尾随换行。数据库可与初始节点同机，连接地址必须能从工作节点的 Pod 网络访问，并且证书与地址匹配。沿用[私有应用配置](k3s.md)的 CA 路径和 TLS 设置。使用 --db-files 时不会创建数据库。三种模式均不迁移项目数据或替换公网入口。

按 [K3s 离线安装](k3s.md)准备与主机架构匹配的 bundle。workloads.tar 需要包含 PostgREST、Edge Runtime、Envoy、Prometheus 以及三种 KEDA 镜像。打包机先预载完整镜像层，使用 Bash 运行下面的命令，再用 k3s pack 将归档加入离线包。单平台镜像标签要与安装器相同。

```bash
node=./scripts/install-supabase-node.sh
docker image save -o workloads.tar postgrest/postgrest:v14.12 supabase/edge-runtime:v1.74.0 \
  envoyproxy/envoy:v1.39.6 prom/prometheus:v3.5.0 $("$node" k3s keda images)
```

在新主机的完整仓库根目录运行。使用独立的安装状态目录，父目录须事先存在。Manager 安装仍需原有软件源及镜像依赖。KEDA YAML 使用[固定版本原始清单](k3s-autoscale.md)。

```bash
node=./scripts/install-supabase-node.sh
sudo install -d -m 0700 /var/lib/sbi
app=(--kubeconfig /etc/rancher/k3s/k3s.yaml --namespace shop-private --name shop
     --secret shop-db-v1 --functions-dir /secure/functions --keda-manifest /secure/keda.yaml
     --pool 4 --budget 40 --rest-max 4 --rest-rps 100 --functions-max 4 --functions-rps 40)
sudo "$node" k3s elastic bootstrap "${app[@]}" --state /var/lib/sbi/shop-host \
  --bundle /secure/offline --digest "$BUNDLE_SHA256" --db-files /secure/db \
  --public-origin https://manager.example.com --certificate-file /secure/manager.crt \
  --certificate-key-file /secure/manager.key
```

bootstrap 使用离线包摘要，先检查输入和镜像再调用已有 Manager standalone 安装与 K3s init，创建专用命名空间和不可变 Secret，随后部署应用层。不可接管同名外部资源。失败时保留已成功的阶段，用相同输入和状态路径续跑。Manager 与应用安装的状态分别保存在指定目录和同级 .app 后缀目录。不要删除账本强制重试。

## 无现有数据库时

打包时在 docker image save 命令中追加 `public.ecr.aws/supabase/postgres:17.6.1.156`。在上面的 bootstrap 命令中将 `--db-files /secure/db` 换成 `--init-postgres`，二者互斥。主机需安装 OpenSSL，预留额外数据库内存、CPU、磁盘与独立备份介质。初始库在同一台 K3s server 运行，只有私有 ClusterIP。建立 postgres 库中的 anon、authenticated 和 authenticator 角色，服务端证书校验及 SCRAM 登录，JWT 验证密钥自动生成。应用 Secret 不含服务端私钥。初始化对象为私有 REST 和 Functions 使用的空业务库，不自动导入业务表、Auth、Storage 或 Realtime 的项目结构，也不会在 Manager 项目列表创建一个 Compose 项目。

数据位于初始节点 /var/lib/sbi/elastic-pg 下的独立目录，固定在初始节点，应用计算工作节点不持有此数据。不要手工复制首次初始化标记。数据丢失、未完成的 staging 目录、集群或密钥归属不一致时停止并检查备份。持久化安装账本、数据库和 Kubernetes Secrets，并在 365 天证书到期前安排证书轮换。本模式只有单份数据，无整机容灾。

## 初始化私有 Supabase 服务

新主机可以将 `--db-files /secure/db` 换成 `--init-supabase --project-origin https://api.example.com`。使用实际 HTTPS 源地址，不带路径。该选项与轻量库、外部数据库互斥。安装前在上面的镜像保存命令中追加以下四个镜像，重新打包并更新摘要。保留仓库里的 `internal/templates/self-hosted-v0.8.0/volumes/db` 初始化脚本。

```text
public.ecr.aws/supabase/postgres:17.6.1.156
supabase/gotrue:v2.189.0
supabase/storage-api:v1.60.4
supabase/realtime:v2.102.3
```

以 shop 为例，命名空间内可通过 shop-auth:9999、shop-storage:5000 和 shop-realtime:4000 访问服务。默认禁止公开注册。源地址用于服务配置，需另配公网网关、域名和 TLS。不会生成 Manager 的 Compose 项目。三个服务与 PostgreSQL 共用初始节点的 Pod，重启会一起中断，计算扩容仅涉及 REST 和 Functions。对象默认使用本机文件目录。请一并备份数据库、objects 目录和不可变 Secret，限制 Secret 的读取权限。数据库证书和预签发的服务令牌有效期为 365 天，需提前安排轮换。

### 可选的第三方登录和共享对象

新建项目时可在 bootstrap 命令中使用以下参数。两项功能可单独启用。

```sh
--init-supabase --project-origin https://api.example.com \
  --social-site-origin https://app.example.com --manual-linking \
  --s3-files /secure/s3
```

选择登录站点后，离线包中将 GoTrue 替换成 `supabase/gotrue:v2.199.0`。首次注册须另行启用 `--allow-signup`，不需要账号绑定时去掉 `--manual-linking`。这一步配置 Auth 的回调和策略，尚需接入 Manager、登录网关和平台应用，详见[第三方登录计划](../superpowers/specs/2026-12-16-k3s-social-continuity.md)。

预先创建可从各核心节点访问的独立 S3 桶。在 /secure/s3 中分别创建 GLOBAL_S3_ENDPOINT、GLOBAL_S3_BUCKET、REGION、AWS_ACCESS_KEY_ID、AWS_SECRET_ACCESS_KEY 同名文件，每个文件仅存一个值，无尾随换行。端点使用 HTTPS，不带路径。私有 CA 可另放 ca.crt。使用 root 所有、权限 0600 的普通文件。安装时写入不可变 Secret。已有本机对象不会自动迁移。

在已有测试镜像的隔离 Docker 主机运行 `python3 -I -B scripts/k3s/elastic_pg_smoke.py --supabase`。测试覆盖重启、重复安装、订单读取、Functions JWT、Auth 设置、Storage 桶列表和 Realtime 租户健康检查。未覆盖公网访问、对象上传或 WebSocket 订阅。

## 已初始化的单节点

已准备好私有命名空间、数据库 Secret 和镜像时，只执行应用层。沿用上面的 app 参数，在受信管理端运行。plan 只读，install 使用本次应用计划的摘要。策略绑定集群、主机、Secret 版本、应用内容及伸缩参数。预检检查节点可分配总量下限和数据库连接预算，不代表当前空闲容量足够。

```bash
plan=$(sudo "$node" k3s elastic plan "${app[@]}")
digest=$(printf '%s' "$plan" | python3 -c 'import json,sys; print(json.load(sys.stdin)["digest"])')
sudo "$node" k3s elastic install "${app[@]}" --state /var/lib/sbi/shop-app --digest "$digest"
```

成功后返回初始计算策略。应用副本由 KEDA/HPA 管理。需要自动购机时另按[计算控制器](k3s-compute.md)配置 ECS 预算、授权和常驻运行，使用独立的计算账本。停止计算控制器不会停止已经启动的云实例。

## 本地演练

只在专用本地 Docker 上执行，需要特权容器和[升级演练](p8-upgrade.md)所列镜像。不要与该演练同时运行。指定新的报告路径。

```bash
python3 -I -B scripts/k3s/elastic_smoke.py --keda-manifest /absolute/keda.yaml \
  --keda-archive /absolute/verified.tar --report /tmp/elastic-new.json
```

通过限制初始节点最多调度 10 个 Pod，使用较低请求阈值和短采样窗口触发调度压力。真实组件包括 PostgreSQL、JWT 业务探针、Prometheus、KEDA、HPA、K3s server 和 agent。云 API、凭据检查与 SSH 引导由本地适配器模拟。检查工作节点上的订单查询、低负载回收及原节点业务复核。实验不涉及云费用，不衡量峰值性能。


## 可选 Manager 管理

使用完整仓库、已构建新版本 Manager 及已完成的单节点部署。以下示例以 root 在 Ubuntu 上运行，仓库位于 /opt/sbi。配置 [compute 的单机策略](k3s-compute.md)并保存为 /etc/sbi/pool.json。只在准备好云账号、私网、实例镜像、专用凭据和预算后，按 [ECS 配置](k3s-ecs.md)额外授权。默认示例不购买机器。一个集群只运行一个调度器，已有账本不得改用新目录。已有部署复用原状态路径并保留原有 Compose 覆盖文件。

```sh
cd /opt/sbi
install -d -m 0700 /etc/sbi
# 仅首次创建。已有配置请核对并保留。
(umask 077; set -C; printf '%s\n' NAMESPACE=shop-private APPLICATION=shop ECS_AUTHORIZATION= > /etc/sbi/compute.env)
install -m 0644 deploy/sbi-compute.service /etc/systemd/system/sbi-compute.service
systemctl daemon-reload
systemctl enable --now sbi-compute.service
test -S /run/sbi-compute/control.sock
docker compose --env-file deploy/.env -f deploy/docker-compose.yml -f deploy/docker-compose.compute.yml up -d --build --no-deps manager
```

启用后在 Projects 页面查看 Compute scaling。默认没有套接字时不展示面板。要让服务启动时允许 ECS 生命周期操作，需由主机管理员在 compute.env 中显式设置 `ECS_AUTHORIZATION=--authorize-ecs 实际集群UID` 并重启控制器。不要在此文件存放密钥。地域、机型、实例镜像、网络和授权上限由主机策略决定。Manager 只读挂载套接字目录，凭据留在主机。控制器与容器约定 UID 10001，确保主机上无其他不受信用户使用此身份。后续重建 Manager 须保留 compute 覆盖文件。

面板允许在主机授权范围内调整节点与月预算上限、暂停和恢复、撤销新购机、查看最近事件。月预算按策略币种 CNY 或 USD 显示，账本以货币单位的百分之一记录。调低上限不强制删除实例、不退回预占。暂停不改变 HPA 或已购机器的计费。撤销购机持久化，不能通过网页恢复授权，保留库存核对和释放能力。变更期间遇到冲突请刷新确认后再操作。未设置此服务时原 CLI 可独立工作。

本地测试使用 `python3 -I -B scripts/k3s/elastic_pg_smoke.py` 和 `python3 -I -B scripts/k3s/compute_manager_smoke.py`，前者与其他 p8up 演练互斥，后者在回环端口启动真实 Manager，使用测试账本及同用户套接字，不连接云端。

如需让面板选择资源组合，在首次创建控制器账本前配置 [ECS 模板](k3s-ecs.md#资源模板)。先暂停伸缩，确认没有受管工作节点和待处理操作，再选择并应用模板。核对预算后恢复。

### 连续增加两个工作节点

在上面的 elastic_smoke.py 命令增加 `--workers 2` 并指定新报告路径。初始节点最多运行 10 个 Pod，第一台新增工作节点最多运行 1 个 Pod，第二台使用正常容量。REST 上限调整为 6 个，连接预算为 60。每次加入和回收后都从原账本重新构建控制器。通过条件包括两台工作节点分别完成带 JWT 的订单查询、节点数按 1 → 2 → 3 → 2 → 1 变化、每次回收后业务探针通过、最终无遗留工作节点或待处理操作。模拟预占不会随回收退回。未指定该参数时仍使用一台工作节点。

## P4 在两台已登记的核心机上建立 PostgreSQL 物理备库

适用于使用本页 `--init-postgres` 或 `--init-supabase` 初始化的本地 PostgreSQL 17。外部库、Docker Compose 和 Patroni 管理的数据库不适用。先按[核心节点流程](k3s-compute.md#自动创建两台持久核心机)完成三台 server 身份登记，保持计算池暂停且没有未决操作。两台新节点须预载同一 PostgreSQL 镜像，保留各一份完整数据和 WAL 所需的本地空间。该操作会在主库创建复制角色，添加来自两个节点 Pod 网段的 TLS 复制规则，并逐台执行全量物理备份。先核实独立备份和回滚方案。

沿用首次 bootstrap 的主机账本以及当前控制器实际使用的策略和账本。以下示例采用 systemd 控制器路径。

```bash
node=./scripts/install-supabase-node.sh
sudo "$node" k3s core-postgres --kubeconfig /etc/rancher/k3s/k3s.yaml \
  --host-state /var/lib/sbi/shop-host --policy /etc/sbi/pool.json \
  --state /var/lib/sbi-compute/state --synchronous
```

首次不带 `--synchronous` 时仅建立流复制。启用同步需要两台备库均追平本次采样的主库 WAL 刷盘位置，且接收端身份、加密连接和流状态符合预期。随后设置 `ANY 1 (sbi_b, sbi_c)`，并核对两台均为 quorum。默认同步提交的事务等待至少一台备库刷盘；若两台备库均不可用，写入可能阻塞。不能依赖此设置保护显式关闭同步提交的会话。再次执行不带同步选项的命令不会关闭已启用的同步策略。

备库位于各自节点的 /var/lib/sbi/elastic-pg 下，只允许本地套接字查询。数据库 Secret 和主机账本须独立保护。未完成的 staging 目录、凭据或系统标识变化须人工核查，不要删除主库或复用其他实例目录。没有永久复制槽，长期离线丢失所需 WAL 时须另行重新播种。该步骤不提供自动提升、旧主隔离、共享对象文件或业务读写入口切换。

本地 Docker 演练使用 `python3 -I -B scripts/k3s/core_pg_smoke.py --supabase`，省略末尾选项可验证轻量库。演练临时停止一个备库 Pod，检查主库继续提交及另一台备库回放，再恢复前者并验证两台账目一致。

## P4 数据库进程故障接管

`k3s core-failover` 是可选的常驻控制器。本节采用上一步已验证同步复制的三数据节点集群。双数据节点和独立仲裁的约束见[起步版](k3s-compute.md#起步版双数据节点和独立仲裁)。初始主机必须仍能执行控制器、访问三个 Ready 节点及其本地磁盘。不要与 Patroni、其他选主程序或重装操作同时使用。维护主库前先停止控制器，避免计划停机触发接管。

部署前确认三台主机都能容纳新的完整数据库副本和历史目录，已另存可恢复的备份，数据库写入使用同步提交。安装器不清理历史数据库目录。记录了项目源地址的 Supabase 集群会在新主重建 Auth 和 Realtime，使用共享 S3 时同时恢复 Storage。使用本地文件时对象留在旧主，Storage 保持离线，避免误用空目录。接管期间应用会中断，客户端需重连。旧账本缺少项目源地址时仅恢复数据库。

在初始主机使用原始 bootstrap 账本及本机 K3s 管理凭据。部署路径示例为 /opt/sbi。将 CLUSTER_UID 与最初授权的集群 UID 人工核对。环境文件仅在首次安装创建。

```bash
install -d -m 0700 /etc/sbi
(umask 077; set -C; printf '%s\n' HOST_STATE=/var/lib/sbi/shop-host "CLUSTER_UID=${CLUSTER_UID:?}" > /etc/sbi/core-failover.env)
install -m 0644 deploy/sbi-core-failover.service /etc/systemd/system/
systemctl daemon-reload
systemctl enable --now sbi-core-failover.service
journalctl -u sbi-core-failover.service -f
```

控制器持有原主机账本锁，每轮间隔 5 秒，探测和恢复耗时另计。

1. 在主库可用时检查同步策略、两台 TLS 接收端、时间线、数据库系统标识和进程启动时间。没有完整样本时禁止提升。三次连续探针失败且 Kubernetes 也报告主库不可用，才进入隔离。
2. 核对部署 UID，缩至零并等原 Pod 退出。在旧主机本地撤销原目录的启动标记。检查控制文件为干净停机、无 postmaster.pid、系统标识相符。失败则停在隔离阶段。节点失联、网络分区、硬断电或数据目录异常时不得手工伪造成功记录。
3. 在两台原备库均已断开上游且 WAL 已回放的条件下选择回放位置最高者，把候选身份和隔离凭证绑定到不可变 ConfigMap。提升响应丢失时按原候选及时间线历史确认结果，不改选另一台。
4. 新主仍要求 ANY 1 同步确认。在另一台机器和旧主机分别新建备库目录，全量复制，等待两台均进入同步候选且追平指定 WAL 位置。使用资源版本检查更新原 PostgreSQL Service，确认只有新主 Pod 为就绪端点。原主机以备库身份回归，原有数据保留供核查。接管耗时包括两次全量复制，具体取决于数据量和磁盘带宽。

出现 blocked 时保留所有账本、选举记录、隔离 Pod 和数据目录，核对控制器日志及集群状态。不可通过恢复原 owner 标记、直接扩回旧主或删除账本解除阻塞。完成切换后不要再运行针对初始主库的 core-postgres。

本地演练使用隔离 Docker，禁止指向生产集群。以下命令分别验证轻量库和 Supabase 初始化库。去掉 --boot-fault 时采用将主库 Deployment 缩到零的故障方式。

```bash
python3 -I -B scripts/k3s/core_pg_smoke.py --failover --boot-fault
python3 -I -B scripts/k3s/core_pg_smoke.py --supabase --failover --boot-fault
```

联测应用时另备本地镜像 `supabase/gotrue:v2.199.0` 和 `cgr.dev/chainguard/minio:latest`，以及上述默认镜像。三台核心机都必须预载接管所需的应用镜像。仅在临时网络中创建测试凭据和 MinIO 桶。

```bash
python3 -I -B scripts/k3s/core_pg_smoke.py --supabase --failover --shared-apps
python3 -I -B scripts/k3s/core_pg_smoke.py --supabase --failover --shared-apps --partition
```

通过原有集群内地址核对故障前后的四个模拟渠道、PKCE 授权跳转、密码登录用户的旧会话及刷新、二进制对象和 Realtime 租户健康状态。授权请求停在跳转响应，未向平台发送请求。此测试不覆盖 OAuth 回调、真实第三方登录或 WebSocket 重连。

### 可选的独立管理通道与节点断网接管

默认控制器仍要求全部核心主机可达。若要覆盖主库业务网络中断，单独部署一份常驻控制器和唯一的主机账本到故障域外。可以使用独立管理机。切换前停止原服务，原子转移整个主机状态目录并保持属主和权限，不允许两份控制器或账本同时运行。初始主机上的控制器无法在自身断电时继续工作。

管理机应能通过独立管理网 SSH 到各台核心机，同时通过不同的 kubeconfig 访问至少两个 K3s API 地址。各地址的证书和集群 UID 都要核对。每轮先用只读请求选定健康端点，变更请求结果不确定时等待下一轮对账。拒绝使用属于其他集群的备用地址。

在独立管理机上使用与前文相同的服务文件，并将 ExecStart 的 --kubeconfig 指向首个可用的管理员配置。在 /etc/sbi/core-failover.env 中追加以下可选参数。不要把 SSH 凭据写入环境文件。

```text
FAILOVER_OPTIONS=--fallback-kubeconfig /etc/sbi/api-b.yaml --fallback-kubeconfig /etc/sbi/api-c.yaml --management /etc/sbi/core-management.json
```

管理映射文件由服务用户持有，禁止组和其他用户写入。以 Kubernetes 节点 UID 为键，每个核心节点各一项。下面展示一项格式。knownHosts 中以节点 UID 为 HostKeyAlias 绑定独立核实过的 SSH 主机公钥。远端需要 root 管理权限，并能通过 crictl 访问 K3s 本机容器运行时。不要将集群密钥或私钥内容填入映射。

```json
{
  "replace-with-node-uid": {
    "name": "node-a",
    "ip": "10.0.0.11",
    "managementHost": "10.1.0.11",
    "knownHosts": "/etc/sbi/management-hosts",
    "identityFile": "/etc/sbi/management-key"
  }
}
```

- 正常时记录数据库容器完整 ID。旧主节点连续三轮不可用时，另两台节点仍须身份一致、Ready，API 多数派可用。管理通道在旧主机上核对数据库系统标识、目录及原容器，撤销其启动标记，执行 PostgreSQL 快速停机，确认原容器已退出且 PID 文件不存在。提升前再次核验本次隔离记录。SSH 不通、容器已被替换、没有可核实的隔离记录时不提升。
- 用幸存的两个数据库节点先恢复一主一同步备库，核验 TLS 复制、回放和原写入口。在 returning 阶段等待旧节点。仅剩的一台同步备库失效时写入可能阻塞，控制器不会降为异步。旧节点恢复后重新检查其身份及隔离记录，等待旧 Pod 清理完毕，在新目录建立第二台备库，校验后恢复三节点监控。
- 管理通道与业务网络同时不可达、断电及 K3s 本身退出时不能假定隔离成功。此流程没有调用云厂商电源接口。对同一主机执行自动重启、复原旧磁盘快照或人工恢复 owner 标记均可能破坏隔离前提。

在本地 Docker 运行以下两组独立演练。脚本选择未持有控制器租约的节点承载主库，在其容器内双向丢弃 eth0 流量，保留 Docker 管理通道。先确认旧主容器仍在运行，再执行与 SSH 路径相同的远端隔离脚本。随后模拟提升回执丢失，核验原 TLS 地址仍能提交，解除断网并核对三台机器的订单。脚本在宿主机执行控制器逻辑，不验证 systemd、SSH 或云电源权限。

```bash
python3 -I -B scripts/k3s/core_pg_smoke.py --failover --partition
python3 -I -B scripts/k3s/core_pg_smoke.py --supabase --failover --partition
```
