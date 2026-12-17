# V2 P1 · 可选 K3s 应用部署

新项目需要分离应用和数据库时，参见 [V3 独立部署与同步高可用](k3s-v3.md)。

入口为 `scripts/install-supabase-node.sh k3s`。只在显式执行以下命令时启用。它不注册 Manager Agent，不改变 Compose、HA 网关、Patroni、数据库所有权或已有副本策略。P1 在独立命名空间运行 PostgREST 和 Functions，需要现有 PostgreSQL 和项目密钥。Manager 界面尚不管理这些工作负载，切勿让两个控制器同时管理同一应用。

## 1. 在可信打包机准备文件

目标为使用 systemd 的 Linux amd64 或 arm64，具备 Python 3.9+、bash、flock、timeout、sha256sum。使用唯一的小写 DNS 主机名。检查系统盘容量、Pod/Service 网段与现有 VPC、Docker 和 HA 端口冲突。初始节点采用内嵌 etcd，禁用 Traefik 和 ServiceLB。按 [K3s 网络要求](https://docs.k3s.io/installation/requirements) 仅开放所需私网通信。不要在已有 K3s 主机上覆盖安装。

从 [同一 K3s release](https://github.com/k3s-io/k3s/releases) 准备对应架构的官方二进制、核心镜像包、校验表和固定版本 [install.sh](https://github.com/k3s-io/k3s/blob/master/install.sh)。示例为 arm64，目录中放 k3s-arm64、k3s-airgap-images-arm64.tar.zst、sha256sum-arm64.txt 和 install.sh。amd64 的二进制名为 k3s。通过可信渠道核对校验表和安装脚本的 SHA-256，分别设为 SUM_SHA 和 INSTALL_SHA。请按安全更新策略选择实际版本。

```bash
node=./scripts/install-supabase-node.sh
docker image save -o workloads.tar postgrest/postgrest:v14.12 supabase/edge-runtime:v1.74.0
digest=$("$node" k3s pack --source ./release --version v1.35.2+k3s1 --arch arm64 \
  --installer-sha256 "$INSTALL_SHA" --checksums-sha256 "$SUM_SHA" \
  --workloads ./workloads.tar --bundle ./offline-arm64)
echo "$digest"
"$node" k3s verify --bundle ./offline-arm64 --arch arm64 --digest "$digest"
```

先确保本地镜像是可信的目标 Linux 架构。省略 workloads 时只打包 K3s 本身，应用发布前必须在所有可调度节点另行导入相同镜像。输出目录必须不存在。将安装入口、scripts/k3s 和包传到每台主机，清单摘要通过独立可信渠道传递。验证只证明与所选输入一致，不能证明来源可信。参见 [K3s 离线安装](https://docs.k3s.io/installation/airgap)。

## 2. 初始化或加入

每台机器只选择一个角色。在目标机设置 node 为安装入口，digest 为该架构的清单摘要，bundle 为包目录。以下三个命令分别用于不同的主机。

```bash
sudo "$node" k3s init --bundle "$bundle" --digest "$digest"
# 在另一台机器加入工作节点
sudo "$node" k3s join-agent --bundle "$bundle" --digest "$digest" \
  --server https://10.0.0.11:6443 --token-file /root/k3s-agent-token
# 在额外的控制节点上逐台执行
sudo "$node" k3s join-server --bundle "$bundle" --digest "$digest" \
  --server https://10.0.0.11:6443 --token-file /root/k3s-server-token
```

将示例地址换成证书覆盖的首台实际私网地址。使用安全通道传输首台 /var/lib/rancher/k3s/server/ 下的 agent-token 或 token，目标文件须 root 持有、0400 或 0600、含 K10 前缀和 CA 摘要。默认 agent-token 可能与控制面令牌相同，按控制面凭据保护。参见 [令牌说明](https://docs.k3s.io/cli/token)。不要在命令行或日志中直接放令牌。

安装器保留 /var/lib/supabase-manager-k3s 私有状态。相同参数可重试，身份、令牌或包变更会被拒绝。启动失败检查 journalctl -u k3s 或 k3s-agent，禁止通过删除状态、etcd 或项目数据重置。首次安装前务必核对地址和证书。单控制节点无整机容灾。增加到三个独立控制节点后再核对 [etcd 仲裁](https://docs.k3s.io/datastore/ha-embedded) 与故障域。K3s 控制面高可用和数据库高可用分别验收。

## 3. 发布、升级和回滚

在可信运维机使用明确的 kubeconfig。预建专用命名空间，限制写权限，使用版本化、不可变的 Secret。下例 secret-files 目录仅供管理员访问，文件内容不要加行尾换行。PGRST_DB_URI 使用具备正确 RLS 角色授权的最小权限数据库连接，启用 sslmode=verify-full，sslrootcert=/etc/pg-ca.crt。pg-ca.crt 是对应的 CA。PGRST_JWT_SECRET 为项目现有 43 位 URL-safe HS256 密钥。数据库需允许应用节点来源，测试环境只放行实际节点 IP 的 TLS 连接。

```bash
cfg=/etc/rancher/k3s/k3s.yaml
kubectl --kubeconfig "$cfg" create namespace shop-private
kubectl --kubeconfig "$cfg" -n shop-private create secret generic shop-db-v1 \
  --from-file=secret-files/PGRST_DB_URI --from-file=secret-files/PGRST_JWT_SECRET \
  --from-file=secret-files/pg-ca.crt
kubectl --kubeconfig "$cfg" -n shop-private patch secret shop-db-v1 -p '{"immutable":true}'
args=(--namespace shop-private --name shop --secret shop-db-v1 --pool 8)
"$node" k3s render "${args[@]}" --functions-dir ./v1
v1=$("$node" k3s deploy --kubeconfig "$cfg" "${args[@]}" --functions-dir ./v1)
echo "$v1"
"$node" k3s deploy --kubeconfig "$cfg" "${args[@]}" --functions-dir ./v2 \
  --rest-replicas 2 --functions-replicas 2
# 需要回滚时，恢复 v1 的完整输入和原始渲染器
"$node" k3s rollback --kubeconfig "$cfg" "${args[@]}" --functions-dir ./v1 --release "$v1"
```

- 函数按 v1/hello/index.ts 组织，最多 8 个，每个最多 16 KiB，可带同目录辅助模块。未传目录时只提供健康端点。函数源码在 ConfigMap，禁止嵌入凭据。镜像策略 Never。Service 在该命名空间内为 shop-rest:3000 与 shop-functions:9000，函数路径 /hello。ClusterIP 只提供集群内寻址，租户隔离须另外配置网络策略。
- 发布前检查 Secret 键、资源标签与服务类型，执行服务端 dry-run，随后应用并等待两个 Deployment 就绪。按实际滚动峰值为 REST 预留连接，至少计算 (副本数 + 1) × pool 并另留监听和排空余量。应用探活不代表所有业务函数都正确。
- 每次串行发布，保存成功输出摘要、源文件、镜像、原参数、脚本版本和旧 Secret。摘要覆盖渲染清单，未覆盖 Secret 内容和镜像标签实际指向。使用不同名称轮换密钥。发布跨资源不具备事务性，失败后查看事件、修复并重试或显式回滚。旧源码 ConfigMap 保留到回滚窗口结束。回滚不改变外部数据。

## 4. 验证记录

2026-12-16 在 Docker Desktop arm64 上以 rancher/k3s:v1.35.2-k3s1 运行隔离集群。先初始化一台 server 并加入一台 agent，导入两种真实应用镜像，使用带 TLS 和 SCRAM 的独立 PostgreSQL。两个节点均通过 Service 查得 id=42、签名函数返回 v1。双副本 v2 及回滚 v1 后在两个节点重复查询均符合预期。无令牌调用返回 401，错误回滚摘要在写入前拒绝。随后通过私网 IP 加入两台控制节点，四节点 Ready。未覆盖证书的容器别名被拒绝。实验结束清理临时容器。

K3s 节点在容器中直接启动，未实际运行 Linux systemd。两种真实应用镜像通过离线打包校验。K3s 发行文件使用模拟样本，尚需在隔离 Linux 主机上验证完整官方离线包、systemd 启停、重启恢复和跨主机网络。没有将现有项目切流或迁移数据库。

```bash
python3 -B -m unittest discover -s scripts/k3s
bash scripts/k3s/test-bootstrap.sh
bash scripts/test-install-supabase-node.sh
bash scripts/test-install-supabase-manager.sh
go test ./...
```

后续应用扩展和迁移分别见[在线增加应用节点](k3s-evolution.md)和[迁移数据](k3s-migration.md)。

按业务 RPS 弹性伸缩见 [Prometheus、KEDA 和 HPA 配置](k3s-autoscale.md)。启用后应先关闭自动伸缩再执行手工发布、应用版本回滚或节点拓扑变更。

## 计算节点自动调度

按[计算节点弹性指南](k3s-compute.md)接入已有工作节点或可选的阿里云 ECS。默认关闭。

## 数据库弹性

[三节点 PostgreSQL 读池与接管](k3s-database.md)提供独立 Docker 测试入口，默认关闭。
