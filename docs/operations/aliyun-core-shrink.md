# P5 从三个受管核心节点回到初始机 A

仅适用于 `k3s cores` 购买、登记并启用同步 `core-postgres` 的集群。操作会中断访问，最终失去跨机容灾。单机上故障可能丢失上个有效备份之后的数据。禁止将此流程用于手工加入的 server、外部数据库、Patroni 或云盘额外挂载。没有单独的两台实例释放授权时，继续保留三台。

## 操作前

1. 留出维护窗口，暂停工作节点购买并回收所有工作节点，停止独立的 core-failover、发布、扩容和写流量。保护原始 host-state 和 state 账本。缩容流程独占两把锁。A 必须保持可调度且容纳整站，管理入口和 kubeconfig 均固定到 A。所有参与机器使用原集群 ID。
2. 在各节点安装同版本 K3s 所需镜像。A 上需要匹配版本的 etcdctl，使用 K3s 默认 etcd 证书目录。管理通道使用[故障接管的受信 SSH 映射](aliyun-elastic-single.md)，包含 A 和两台拟退出节点。两台受管节点仅允许本项目数据库副本和已完成的本项目隔离 Pod。提前迁移其他工作负载。遇到挂载卷、外部 Pod、未知 etcd 成员或身份漂移时停止。
3. 启用第三方登录时，先按[登录层缩回与再扩展](k3s-social-gateway.md#p5-将双网关和-manager-收回-a-并再次扩展)执行 `social_resize.py single`，核验 Manager 持久卷和单网关均位于 A。缩容命令需追加 `--social-state /secure/social-resize` 指向已完成的登录层账本。控制器会复查资源 UID、Secret 内容摘要和副本数。不得只应用 `--single` 渲染清单。Supabase 项目需要已登记的项目源地址和共享 S3。对象保留在原共享桶，不迁移到 A 的空目录。恢复点必须在退出节点之外，包含数据库、etcd、Manager、签名密钥、对象和网关状态。为该项目准备可恢复的备份文件或清单，以及经过审核的站点探针程序。
4. 备份文件和探针程序使用运行用户所有的普通文件，禁止组或其他用户写入。探针必须是可执行文件，超时 300 秒。从标准输入读取 JSON，字段为 nonce、stage、cluster、project、system、backup 和 checks。backup 为原文件的 SHA-256。程序须独立核对恢复点及系统标识，验证异地恢复、A 容量、维护窗口、应用入口、已提交数据与 Manager。Supabase 项目还要检查会话刷新、身份、对象和 Realtime。启用第三方登录时须验证授权和网关。输出 JSON，原样返回 nonce，仅把实际通过的 checks 字段分别置为布尔 true。任何失败退出非零。没有可用的探针时不得以固定成功响应替代。此程序由部署方提供，通用控制器无法自行核对外部平台和异地介质。

## 显式授权

以下模板中的 UID 和两个实例 ID 需要现场逐项核对，实例 ID 按原计算账本 coreBuild.members 顺序填写。不要填写 A。控制器按逆序逐台退出。

```bash
scripts/install-supabase-node.sh k3s core-shrink \
  --policy /secure/policy.json --plan /secure/cores.json \
  --state /secure/compute --host-state /secure/host \
  --kubeconfig /etc/rancher/k3s/k3s.yaml --management /secure/management.json \
  --backup /secure/recovery-manifest --probe /secure/verify-recovery \
  --authorize-single CLUSTER_UID --authorize-release i-FIRST,i-SECOND
```

如果主库在其他机器，先固定停机前的 WAL、隔离现主，在 A 已追平最高可回放位置后才允许提升，重新建立同步复制并验证原地址。随后关闭跨机同步等待，保留本地同步提交和 fsync，禁用复制角色，原项目 TLS、JWT、身份和对象配置继续使用。每次退出前检查入口、应用和复制状态。通过 etcdctl 在仍有仲裁时移除指定成员，经独立通道停止该节点 K3s，再按 UID 和资源版本删除节点并核对成员。只在原购买记录、ECS 标签、系统盘和网络身份再次匹配时解除释放保护，按正常停机和删除流程轮询消失。两成员阶段任一成员故障都可能失去仲裁。

## 中断和恢复

阶段写入原账本。中途中止后，保留机器与目录，核查仲裁、备份、写入和当次退出对象，使用相同参数重试。不要重建账本、放开自动购买、强制删除节点或手工提升其他库。若有无法证明的写历史，暂停并按异地备份恢复流程处理。完成后计算池仍暂停，重新检查登录、对象、写入和备份，再决定是否恢复业务。日后扩建使用新的受管主机，重新执行 cores 和同步 core-postgres 后再恢复故障控制器，随后用原登录层账本和原清单执行 `social_resize.py pair` 验证双网关。

本地回归入口为 `python3 -I -B scripts/k3s/core_shrink_smoke.py --etcdctl /path/to/linux-etcdctl`。加 `--moved` 时先模拟一次主库故障。演练仅涉及隔离 Docker 网络，真实执行 K3s、etcd 和 PostgreSQL。云释放、站点备份探针和 SSH 为本地替身，不能作为线上释放授权。

## 2026-12-16 本地演练记录

轻量 PostgreSQL 两轮均完成 3 → 1 → 3。第一轮从 A 正常缩回。第二轮先停止 A 上的数据库 Deployment，故障接管后再隔离新主，把追平的 A 选回。A 从本轮提升的数据目录恢复，查询确认 HBA 规则无错误、fsync 和 synchronous_commit 打开、无需远程同步确认且复制角色已禁止登录。两轮均在 A 单机阶段写入订单，再启动两台全新的 K3s server，重建同步复制后写入第三笔，三份数据库均为三行，控制器回到监控阶段。

使用本机 Docker 中的 K3s v1.34.5+k3s1 和临时编译的 Linux arm64 etcdctl v3.6.5。以上两轮未运行真实 ECS、SSH、生产站点验证程序或异地备份恢复。另一次[带四渠道登录的 Supabase 演练](k3s-social-gateway.md#本地联合演练)也完成了先切主再回迁的 3 → 1 → 3 流程，验证原会话、身份、对象、单机和双网关。该轮 Manager 始终在 A 上，未测试真实云盘迁移。
