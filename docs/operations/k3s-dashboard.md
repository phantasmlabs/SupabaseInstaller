# P7 · Manager 弹性容量面板

在已启用集群模式的 Manager 打开 **Clusters → Elastic capacity**。默认关闭。单机模式不注册接口，未登录不能读取快照。当前一个 Manager 指向一个应用快照。面板不执行扩缩、故障切换或云主机购买。

## 在运维机采集

复用 P3 的应用名、命名空间和 kubeconfig。授权仅读取节点、kube-system 命名空间、应用工作负载、Service、KEDA、HPA 及 Prometheus 的 services/proxy。运维机独立保留凭据，Manager 容器只挂载导出目录。示例假定运维机与 Manager 在同一台 Linux 主机，已创建仅供读取快照的本地组 sbi-dashboard，运维账号属于该组。

```bash
out=/var/lib/sbi/dashboard
sudo install -d -m 2750 -o "$(id -un)" -g sbi-dashboard "$out"
./scripts/install-supabase-node.sh k3s dashboard \
  --kubeconfig /etc/rancher/k3s/k3s.yaml --namespace lab --name shop --output "$out"
```

如需 P4 计算池记录，附加 --policy 和 --compute-state，分别指向原策略文件与账本目录。仅当集群 UID、命名空间、应用名及策略摘要一致才导出。P5 使用 --database-state 和 --database-pool 显式配对。数据库账本只校验池名，请核实该池服务于目标应用。数据库角色、恢复进度和失败次数来自最近保存的账本，不能用来确认实时写主。计算池和数据库事件各最多保留控制器已有的 100 条。预算预留按策略最小货币单位展示，不代表实际账单。

用系统定时器每分钟执行上述一次性命令，使用绝对路径和 flock 避免重叠。仅发布完整的 status.json，模式 0640，同目录原子替换。若 Manager 位于其他主机，仅同步这一个脱敏文件并在目标目录原子替换，保持两端时钟同步。切勿挂载 kubeconfig、账本目录、策略目录或 Docker 套接字。

## 启用与回退

在原集群的 Compose 文件列表中追加 deploy/docker-compose.elastic-dashboard.yml，设置 HA_ELASTIC_DIR 为导出目录的绝对路径，HA_ELASTIC_GID 为 sbi-dashboard 组的数字 GID。保持 MANAGER_MODE=cluster，使用包含此变更的前后端镜像，按现有发布方式重新部署 Manager。非容器部署直接设置 HA_ELASTIC_SNAPSHOT 为 status.json 的绝对路径。重新登录后打开 Clusters。关闭时移除该覆盖文件或快照变量并重启 Manager，再停止定时器。

面板每 30 秒读取一次 /api/ha/elastic。超过 120 秒的记录只展示历史值，隐藏扩缩信号。采集失败保留上次成功记录。缺少指标时不将缺失值视为零。扩缩信号来自 P4 的调度需求判断，实际行动还取决于连续窗口、冷却期、预算和在途操作。REST 滚动发布所需连接数按两代副本和监听连接计算。接口返回 503 时检查只读目录权限、快照格式、文件大小（不超过 256 KiB）和时钟。
