# P8 本地 K3s 应用升级、业务回退及 P7 采样

从仓库根目录执行。测试会新建名为 p8up-net 的内部网络、一个特权 K3s 容器 p8up-k3s 和一个隔离的 PostgreSQL 容器 p8up-pg。仅在允许特权容器的专用本地 Docker 引擎上运行。不要在共享生产引擎上执行。脚本不读取主机 kubeconfig，不发布主机端口，不修改其他集群。已存在同名网络时会拒绝创建；不要并发执行两次。正常结束及异常退出都尝试按本次创建的 ID 清理容器、匿名卷和网络。

准备 Python 3.9+、OpenSSL 3、bash 和 Docker。预载 scripts/k3s/p8_upgrade.py 的 K3S、PG 和 IMAGES 全部对应本机架构的镜像。按 [P3 说明](k3s-autoscale.md) 准备原版 KEDA 2.19.0 安装清单，执行时核对固定摘要。K3s 内导入本地镜像归档，复用原安装器命令。预留 4 核、至少 4 GiB 空闲内存及足够存放镜像归档与容器层的磁盘空间。

```bash
python3 -B scripts/k3s/p8_upgrade.py \
  --keda-manifest /absolute/path/to/keda.yaml \
  --keda-archive /absolute/path/to/verified-keda.tar \
  --report /tmp/p8-upgrade.json
```

如果本地 Docker 能导出完整的目标平台 KEDA 镜像，可省略 --keda-archive。Docker Desktop 在只含部分平台层的多架构索引上可能报 content digest not found。此时应使用受信任且已验证的原生单平台 OCI tar 包，包含 keda.IMAGES 中三个完整镜像及标签。该选项取代从 Docker 导出 KEDA 镜像的步骤，仍然检查安装清单 SHA-256。脚本不会验证归档的供应链签名。不要使用来源不明的镜像或归档。

通过条件包括以下各项。

- 执行 deploy 发版 V1 与 V2，访问私网 ClusterIP，断言 JWT 保护的报价函数返回对应版本，REST 返回固定测试记录。数据库连接启用 TLS、证书校验和 SCRAM。
- 以 V1 摘要搭配 V2 输入执行 rollback，确认校验拒绝且 V2 可用。以原始输入和摘要还原 V1。
- 发布健康检查通过但实际请求返回 HTTP 503 的测试版本，确认业务故障后由演练脚本调用 rollback，核对 V1 摘要和功能恢复。businessFailureRecoverySeconds 自调用回滚前起算，包含部署等待与三轮业务复核，不含故障发现时间。该项验证演练中的受控回退，不能视为生产升级自动恢复承诺。
- 开启 P3 自动伸缩后尝试手工发版，确认互斥。在两个业务入口分别发起至少 24 次真实请求，通过 P7 dashboard 取得同一节点、两个受控服务的非零 RPS 和滚动更新所需连接数。停用伸缩，按保存的摘要依次恢复 V2、V1。
- 检查退出码为零、报告 status 为 passed、cleanup 为 true。dashboard 字段包含采样时刻和测试集群标识，不能作为在线实时健康证明。

范围仅覆盖单机 K3s 的应用发布。没有测试 K3s 发行版跨版本升级、Manager 数据库格式回退、跨主机流量连续性或数据库主从容灾。REST 数据未做变更，测试不计写入 RPO。多机滚动升级时应另行测量部署期间的错误率、持久数据核账、故障域独立性和恢复时间。


## 本地证据

[完整复跑记录](../superpowers/specs/p8-upgrade.json)从空集群开始，使用本机架构离线归档。故障版本回退至 V1 并复核 REST 与 Functions 共耗时 11.99 秒。KEDA 管理期间 P7 快照包含两项非零 RPS，并通过 Manager 认证接口核对。此次应用演练使用独立临时 PostgreSQL，三节点故障切换另行演练。临时容器和网络已清理。K3s 自身跨版本升级见[独立控制面演练](p8-control.md)。
