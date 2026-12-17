# K3s 第三方登录网关与 Manager

本方案用于选择了 `--init-supabase --social-site-origin` 的项目。保留 Compose 的 Unix socket 部署方式。K3s 使用独立登录域名、两个跨主机网关、一个持久化 Manager 和一份共享授权账本。该清单按一个项目、一个命名空间生成，默认只生成私网 ClusterIP，不自动开通公网或申请证书。

## 安装前

- 准备项目安装时的主机状态目录及指向同一集群的 kubeconfig。安装器读取已提交的记录，核对集群 UID、Auth Service 所有权、主库选择器、固定端口、私网地址和不可变项目 Secret UID。切主进行中不重新生成清单，等原有 Service 恢复。域名须使用小写 HTTPS 域名，不带端口或路径。
- 在各候选节点导入使用本版本代码构建的 Manager 及 OAuth 网关镜像。镜像不会在线拉取。启用集群 DNS。为两个网关准备不同的可调度主机。单节点必须显式指定 `--single`，此时无网关冗余。
- 在项目命名空间预备专属、可写的 Manager 数据 PVC 和管理凭据 Secret。PVC 必须支持 UID/GID 10001，单写挂载，并能在计划故障域恢复。已有 Manager 迁入时先备份、停止原实例，在独立卷上恢复完整控制面数据库和原加密密钥，核实管理账号和项目归属。不要同时运行两份针对同一项目的管理端。清单不会自动迁移 Compose 或部署 Provisioner。
- 管理凭据 Secret 包含 `MASTER_ENCRYPTION_KEY`、`PROVISIONER_TOKEN`、`PROVISIONER_URL`。Provisioner 须仅通过受控私网可达，令牌与服务端一致。管理端就绪探针会检查它。私有桥接单独发布地址，由网关通过双向 TLS 验证授权账本就绪状态，Provisioner 维护期间已配置的渠道不依赖其探针。项目 Secret 只向 Manager 只读投射 `service`，无需复制数据库口令。严格限制有权修改命名空间资源、管理 Secret 或登录容器的主体，使用可信集群网络保护 Manager 访问内部 Auth 的链路。
- 为私有桥接签发独立 CA 和两份不同的 TLS 身份，分别存入服务端、客户端 Secret。两份均含 `ca.crt`、`tls.crt` 和 `tls.key`，不得包含 CA 私钥。服务端证书需 serverAuth 和 DNS SAN `social-bridge`，客户端需 clientAuth 和 DNS SAN `oauth-gateway`。Manager 的 `SOCIAL_BRIDGE_ADDR=:8443` 仅承载网关使用的私有接口，TLS 1.3 双向验证，禁止公开此端口。网关仅挂载客户端身份，不挂载 Manager 数据或项目 Secret。证书更新后有序重启服务。
- 跨 Manager 恢复建议使用独立三成员 etcd 集群，限制专用客户端的授权前缀和租约权限。不要复用 K3s 管理证书。将三个逗号分隔的 `https://主机:2379` 地址写入管理凭据 Secret 的 `SOCIAL_ETCD_ENDPOINTS`，将一次生成并持久保存的 32 位十六进制随机项目代号写入 `SOCIAL_GRANT_EPOCH`。另建含 `server-ca.crt`、`client.crt`、`client.key` 的只读 Secret。省略 `--grant-tls` 时两个网关仍共享 Manager 卷上的 SQLite 授权账本，不能在 Manager 失去数据卷时继续消费。严禁从历史备份恢复已消费的一次性凭证。灾难恢复时切换新的 epoch，使旧授权全部失效。

## 渲染与部署

以下示例使用已建立的命名空间和资源。将镜像标签替换为实际导入的版本。输出仅含挂载引用及绑定元数据，先检查目标，再使用同一 kubeconfig 应用。

```sh
KUBECONFIG=/etc/rancher/k3s/k3s.yaml
export KUBECONFIG
python3 -I -B scripts/k3s/social_gateway.py \
  --host-state /secure/host-state --kubeconfig "$KUBECONFIG" \
  --manager-image supabase-manager:release --gateway-image supabase-oauth-gateway:release \
  --credentials social-manager-env --pvc social-manager-data \
  --manager-tls social-server --gateway-tls social-client --grant-tls social-quorum \
  --manager-origin https://manager.example.com --login-origin https://login.example.com \
  > social.json
kubectl apply --dry-run=server -f social.json
kubectl apply -f social.json
kubectl -n shop get pods,services -o wide
```

将 `shop` 换为实际命名空间。将管理域名的私有 HTTPS 入口指向 `social-manager:8080`，登录域名的独立 HTTPS 入口指向 `oauth-gateway-all:8081`。两个副本各有单独的探测 Service，分别是 `oauth-gateway` 和 `oauth-gateway-b`。无需会话黏性。登录入口仅允许受支持渠道的 OAuth 路径，保留原始路径与参数，关闭含查询串、令牌或授权码的访问日志，禁用代理重试，给回调预留超过 105 秒。为 GoTrue 配置可达的登录域名及受信任的证书。验证平台回调、站点回调、GoTrue 回调和管理员域名彼此对应，详见[第三方登录](social-login.md)。

## 故障行为和边界

- 一次性状态、兑换码、用户信息票据按项目、渠道、配置代次和阶段隔离。网关 A 签发后，网关 B 能通过同一账本接续。已消费、过期、已轮换或结果不确定的凭证拒绝重放，需从应用重新登录。网关进程不会在本地回退签发。
- 数据库切换时仅重试只读 Auth 就绪探测，最多 85 秒，故障后需连续两次成功。已发送给真实平台的兑换请求不会被网关自动重发。健康探针不代表真实平台授权成功。
- 网关副本使用硬反亲和。滚动升级时逐个替换并等候各自健康，避免同时重建。由双机变单机时，先确认保留副本可用，再单独下线第二个 Deployment 和 Service。应用单机清单本身不会删除已有对象。保留稳定的项目 ID、域名、绑定、主密钥和账本代次。
- Manager 使用一个持久化写入实例；其停机、PVC 隔离、私有桥接或账本失去可用性时，就绪检查会失败。网关双副本只覆盖单个网关或其所在主机故障，不能替代管理面和存储层的容灾。

## P5 将双网关和 Manager 收回 A 并再次扩展

本步骤只处理由本页双网关清单部署的登录层，必须在移除核心节点之前完成。保留首次渲染的完整 `social.json`，保存为当前操作者所有、组及其他用户不可写的普通文件。不要从线上临时导出替代原清单。首次按 `--single` 部署的项目没有第二个 Deployment，应先在扩容后应用完整双网关清单并验证两端可用，再采用以下流程。

1. 安排维护窗口，暂停扩缩容、发布和选主控制器，验证可恢复备份、管理面主密钥及应用入口。确认 A 容量、镜像、集群 DNS、登录域名、外部账本和 Provisioner 均不依赖待移除主机。独立三成员授权账本不可随着两个核心节点一同下线。不要在缩容时更改账本代次或切换存储后端。
2. 核实授权的 kube-system UID、Manager 数据 PVC 和其绑定的 PV UID。若 Manager 已在 A，省略 `--authorize-volume`。若在其他已登记核心机，仅支持明确允许跨节点挂载、满足 A 拓扑限制的单写 CSI 卷。实际可挂载性还取决于云盘和 CSI 驱动，请先核对可用区、快照及驱动。跨区不兼容、hostPath 和本地盘不得按此命令强制迁移。必须另行备份恢复并验证。
3. 使用独立的私有状态目录，先执行 `single`。命令核对授权集群、原渲染清单、配置、项目和资源绑定，逐项检查 UID 和资源版本。先确认主网关可用，停止第二个网关，随后用 Recreate 让单写 Manager 在 A 重新挂载同一 PVC，并固定主网关于 A。期间可能短暂中断，客户端需重连。不会删除凭据、数据卷、备用 Deployment 或云实例。

```sh
python3 -I -B scripts/k3s/social_resize.py single \
  --host-state /secure/host-state --state /secure/social-resize --manifest social.json \
  --kubeconfig "$KUBECONFIG" --authorize-cluster "$CLUSTER_UID" \
  --accept-single --authorize-volume "$MANAGER_PV_UID"
```

4. 仅当命令返回 `single`，并已从业务入口验证既有登录会话、身份映射、未消费授权、已消费凭证拒绝重放、渠道管理及数据读写后，再进入数据库回迁与核心成员缩减。命令只检查控制面、卷和路由，不代替公网登录验收。任何失败都先保留三台主机和原账本，查明卷、Pod、入口或凭据异常，再以原参数重试。不得强删原写入 Pod 或强制卸载磁盘。
5. 再次加机后，镜像和节点就绪，在同一状态目录与原始双网关清单上恢复第二个实例。核对两个不同主机上的就绪网关及聚合 Service 端点，然后重新验证跨实例回调。

```sh
python3 -I -B scripts/k3s/social_resize.py pair \
  --host-state /secure/host-state --state /secure/social-resize --manifest social.json \
  --kubeconfig "$KUBECONFIG" --authorize-cluster "$CLUSTER_UID"
```

若另行升级镜像、轮换 Secret 或更换管理面 PVC，原操作账本将拒绝自动接管变更后的对象，需单独核查并建立新基线。维护窗口内不要同时使用另一份控制器或清单更改同一部署。

## 本地联合演练

安装器的 `k3s social-gateway`、`k3s social-resize` 分别调用上述两个 Python 入口。不要在生产集群运行下面的故障脚本。使用 arm64 Docker、本地 Go 工具链及[三节点应用演练](aliyun-elastic-single.md)所列镜像，预留空间供打包与各节点导入。二次扩容测试另需可信 Linux arm64 的 etcdctl 可执行文件。

```sh
python3 -I -B scripts/k3s/core_pg_smoke.py --supabase --failover --shared-apps --partition --social
python3 -I -B scripts/k3s/core_shrink_smoke.py --etcdctl /path/to/etcdctl --social --moved
```

第一条命令由测试程序调用 Manager 的项目绑定和渠道保存逻辑，使用专用 CA 建立私有桥接。四个渠道在原主所在节点的网关发起 PKCE 登录，保留 Pod 数据卷重启 Manager 进程，然后断网切主，由另一个网关消费回调，核对重复回调被拒绝、GoTrue 签发会话及身份渠道。外部平台交换由带 sociallab 构建标签的测试程序模拟，浏览器、平台审核、外网证书与真实 OAuth 提供商不在本轮范围内。Manager 运行在存活节点，使用临时本地授权数据库。

第二条命令把 Manager 固定在 A，验证四渠道先在不同网关发起和完成登录，随后保留 A 上的网关，将数据库切离 A 再迁回。缩至单机和再次扩展后，分别刷新原会话、重新发起四渠道登录，检查同一用户 ID 及对象内容。演练直接调整隔离测试网关，云端购买释放及站点专用恢复探针使用替身。不能据此推断生产 PVC 已成功迁移、真实备份已恢复或原始控制面服务器断电后仍可用。
