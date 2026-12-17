# V2 P3 · 按业务请求量自动调整应用副本

适用于显式选择 [K3s 应用部署](k3s.md) 的私有 PostgREST 和 Functions。默认关闭。现有 Compose、Manager HA 自动伸缩和数据库仲裁保持原配置。一个工作负载只允许一套控制器。不要让 GitOps、手工 kubectl scale、Manager 和 HPA 同时管理同一批副本。本阶段不会创建机器或数据库副本。

## 环境和离线准备

需要 K3s 默认 IPv4 网络和 cluster.local DNS，私有命名空间以及可用的 P1 服务。所有可能被调度到的节点都应已导入应用、计量、Prometheus 和 KEDA 的目标架构镜像。确认应用、两份代理、监控和控制器均有足够资源。使用受信运维机和显式指定的 kubeconfig。安装 KEDA 需要集群管理权限。应用操作需要读取部署、节点、Service、HPA 及 ScaledObject，管理本应用的监控资源、Service、Deployment、ScaledObject 并通过 services/proxy 查询 Prometheus。

```bash
node=./scripts/install-supabase-node.sh
cfg=/etc/rancher/k3s/k3s.yaml
"$node" k3s keda images
```

从 [KEDA 2.19.0 官方发布](https://github.com/kedacore/keda/releases/download/v2.19.0/keda-2.19.0.yaml) 取得原始 YAML，保持字节不变。安装器核对 SHA-256，设置镜像拉取策略 Never 并增加安装归属标签。三种 KEDA 镜像以 images 命令输出为准。另需 envoyproxy/envoy:v1.39.6 和 prom/prometheus:v3.5.0。可与 P1 应用镜像一起制作 workloads.tar。也可将校验过、包含目标架构所有镜像层的归档在每台现有节点通过 sudo k3s ctr -n k8s.io images import 导入，再用 sudo k3s crictl images 检查标签。仅有 OCI 索引的归档不够。

```bash
"$node" k3s keda install --kubeconfig "$cfg" --manifest /secure/keda-2.19.0.yaml
"$node" k3s keda check --kubeconfig "$cfg"
```

KEDA 是集群级组件。安装拒绝接管第三方维护的同名资源和外部指标 API。已有兼容 KEDA 集群可跳过安装，先核实其管理范围、外部指标和 webhook 正常。check 针对官方默认命名。

## 启用、查看和关闭

```bash
app=(--kubeconfig "$cfg" --namespace shop-private --name shop)
"$node" k3s autoscale enable "${app[@]}" --pool 4 --budget 40 \
  --rest-min 1 --rest-max 4 --rest-rps 250 \
  --functions-min 1 --functions-max 4 --functions-rps 40 --stabilization 30
"$node" k3s autoscale status "${app[@]}"
kubectl --kubeconfig "$cfg" -n shop-private get scaledobject,hpa,deployment
# 需要手工发布、拓扑变更或撤销时使用
"$node" k3s autoscale disable "${app[@]}"
```

- 参数是实验示例。pool 必须与实际 PGRST_DB_POOL 一致。budget 是预留其他业务和管理连接后的应用额度，至少为 2 × REST 上限 × (pool + 1)，包括新旧两代和监听连接。预算是配置校验，无法替代数据库实时监控。P2 已固定拓扑时，两类最小值都要覆盖 P2 节点数，且不得突破原预算。K3s 不会突破原有节点亲和约束。
- 两个 RPS 目标独立配置，单位为每副本每秒上游请求，含上游业务错误。两个 Envoy 代理接收原 Service 的新连接，经内部 DNS 发现应用 Pod。原 Service 名、端口和 ClusterIP 不变。仅经过这些代理的 HTTP 请求计数，长连接初次切换后可能仍直达原 Pod。REST 探活使用独立端口，Functions 的 /health 排除。内部后端 Service 和 Pod IP 不能作为业务入口。
- Prometheus 每 3 秒抓取，用 30 秒窗口计算速率。两份样本须完整且新鲜。指标丢失时不返回假零，status 中 rps 为 null 需检查计量或查询权限。单实例 Prometheus 使用临时存储，重启后需积累新样本。部署前应通过网络策略限制指标端点和应用访问。
- KEDA 创建每个服务的 HPA。期望副本约为总 RPS 除以单副本目标再向上取整，受上下限、HPA 容差、同步周期和稳定窗口影响。默认缩容稳定期 120 秒，示例为 30 秒。每 30 秒最多缩减 50%，至少保留一个。默认不启用缩至零。负载快速变化时仍需容量余量。
- 监控就绪后才锁定两个 Deployment、安装策略和修改 Service 路由。串行执行同一项目的变更。中途失败时查看 status 和 Kubernetes 事件，原参数重试或 disable。两个 Service 分别更新，不保证原子切流。禁用先恢复直接路由，再删除本应用策略、等待 HPA 清理和原副本恢复，最后解除锁。保留共用 KEDA 和本应用的计量资源以便重新启用，仍有资源开销。若控制器不可用，先恢复控制器并重试，禁止手工删除归属注解。
