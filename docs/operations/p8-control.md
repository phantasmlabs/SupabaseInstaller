# P8 · K3s 控制面跨版本演练

在专用本地 Docker 引擎预载 `rancher/k3s:v1.34.5-k3s1`、`rancher/k3s:v1.35.2-k3s1`、`rancher/mirrored-pause:3.6` 和 `busybox:1.37.0`。需要特权容器。脚本新建随机命名的内部网络和专用卷，不使用宿主 kubeconfig，不暴露端口。报告必须使用新路径。

```sh
python3 -I -B scripts/k3s/p8_control.py --report /tmp/p8-control.json
```

测试两个独立集群。单节点 SQLite 用于补充验证，安装器的嵌入式 etcd 路径使用三个 server 容器。

1. 在 1.34.5 上创建检查点和 HTTP Deployment。SQLite 停机冷复制 server 目录。etcd 使用 K3s 原生快照。保留节点身份与原始 server token。
2. 使用原数据卷逐台替换为 1.35.2，等待各节点 API 和 kubelet 就绪，再继续下一台。验证旧检查点，写入升级后的新对象，修改并读回检查点。
3. 停止全部 server。SQLite 把冷备复制到空卷。etcd 使用旧版二进制在首节点执行 cluster-reset 和快照恢复，再以空数据卷重新加入另外两个节点。每个阶段检查各 API 的版本和 readyz、节点 Ready、Deployment 重建、Pod 内 HTTP 响应和 API 写入。恢复后还要求旧检查点存在、升级后新建的对象消失。
4. 清理实验容器、卷和网络。若进程被强杀，按日志中本次唯一的 p8cp 前缀逐项核对残留，不做全局 prune。

回滚会丢弃快照之后的控制面变更。实际变更前需冻结发布并单独备份业务数据库和卷，异机安全保存快照与 token。参见 [K3s 回滚说明](https://docs.k3s.io/upgrades/roll-back) 和 [备份恢复说明](https://docs.k3s.io/datastore/backup-restore)。

计时包括相应阶段的容器启动和探针，SQLite 升级计时从冷备完成后开始。单独统计的阶段耗时不能用作业务中断时长。此处禁用 DNS、入口和存储等附加组件，未测负载均衡入口、持续业务无损、systemd 安装包更换或真实故障域。业务应用版本回退参见[应用演练](p8-upgrade.md)。

## 单节点退出 137 排查与复测

原始容器已删除，Docker Desktop 留存的时间线显示查询退出后约 7 毫秒容器 shim 断开，随后脚本才发起清理。旧脚本在 8 个独立 SQLite 周期中失败 1 次；另一次重复还原同一份冷备时复现了原始的 /version 查询退出 137。两次复现均存在以下顺序。

1. 启动初期，旧探针通过 docker exec 检查 containerd socket。K3s 启用 cgroup v2 子树控制器时，写 cgroup.subtree_control 返回 device or resource busy。
2. kubelet 找不到 kubepods/pids.max，报告顶层 QoS cgroup 缺少控制器，K3s 主进程退出 1，Docker 记录 OOMKilled=false。容器终止时正在运行的 kubectl 被杀，调用方看到 137。
3. 在隔离的私有 cgroup 命名空间中做对照。PID 1 移入 init 子组后、启用 pids 前插入 docker exec 进程会得到 Resource busy。相同时序不插入进程时启用成功。提前到 PID 迁移前插入进程未稳定触发故障，问题与启动时序有关。

修复后使用 Docker inspect 和 logs 等待 containerd 启动，随后才进入容器检查 socket 和控制器。恢复时检查新 kubelet 租约时间晚于容器启动，拒绝旧 Ready 状态。遇到 137 立即失败，非正常停机禁止继续复制数据。运行下列命令重放五轮，每轮使用不同网络、卷与密钥。此模式单独生成稳定性证据，不能替代含三节点 etcd 的完整报告。

```sh
python3 -I -B scripts/k3s/p8_control.py --sqlite-rounds 5 --report /tmp/p8-control-stability.json
```

[五轮专项报告](../superpowers/specs/p8-control-stability.json)中升级平均 8.29 秒，回滚平均 10.39 秒。另有[完整控制面复测](../superpowers/specs/p8-control.json)，包含一次独立的单节点周期和三节点 etcd 周期。
