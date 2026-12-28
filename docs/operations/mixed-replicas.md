# Mixed 节点的应用副本策略

仅适用于已完成演进的 V3 mixed 数据节点 A/B。纯备库和见证不参与应用调度。保留 REST、用户 Edge Functions 的原有调度和 HPA。服务不会购机或更改数据库自动接管条件。

## 配置与撤销

现有 `sbi-mixed-capacity@项目名.service` 默认继续自动管理 Auth、Storage，各 1 至 2 个副本。需要固定时，为该项目的服务实例添加 systemd drop-in，例如下列配置固定 Auth 为 2，Storage 仍自动调节。将示例操作号替换为登记的项目 operation，不能使用其他项目的值。

```ini
[Service]
Environment='SBI_MIXED_REPLICAS={"operation":"0123456789abcdef0123456789abcdef","replicas":{"auth":2}}'
```

仅支持 auth 和 storage，指定值必须是整数 1 或 2。两者可以分别设置。重新加载 systemd 并重启该项目的容量服务后生效。撤销时移除该项并重启容量服务。不要修改接管服务、数据库或已有 join.env。固定双副本会在压力下保持已运行的两个实例，需要为其预留资源。通过该实例的 journal 查看容量、冷却、冲突和延迟原因。

原有 20 秒采样、连续两次过热缩容、紧急内存保护和 120 秒冷却继续适用于自动角色。固定扩容要求两端 CPU 使用率均不超过 75%，保留 384 MiB 后为新增 Auth、Storage 分别预留 128、192 MiB。固定收回到 A 需要 A 另有 256 MiB 滚动空间。共享 S3、不可变密钥及版本、每个服务总池 8、应用归属、数据库系统号、登记的 TLS 同步接收端及见证必须通过检查。发现自定义资源、其他控制器、接管中或未完成的滚动更新即暂停。分服务提交，按 UID、资源版本和原规格比较后写入。若中途发生冲突，保留已完成的步骤，核对实际状态后再恢复调度。

### 按真实 Storage 任务数扩缩

当项目使用经核对的本库 pg-boss v10 或 v12 队列时，可为没有固定副本数的 Storage 配置独立的高低水位。在原项目容量服务的 drop-in 中使用以下形状，并替换实际 operation。

```ini
[Service]
Environment='SBI_MIXED_REPLICAS={"operation":"0123456789abcdef0123456789abcdef","replicas":{},"storageQueue":{"scaleOut":5,"scaleIn":1}}'
```

连续两次达到扩容阈值才允许增加副本，连续十二次不高于回收阈值才按低负载收回。默认采样间隔 20 秒，间隔异常会重计。容量、连接预算、控制器和同步健康检查仍然生效，节点过载保护优先。未启用本地队列、数据源不明确、权限或样本异常均会暂停该轮动作。TCP backlog 不参与任务调度。此设置不会替项目开启 pg-boss 或迁移任务。建议同时在 Cluster alerts 设置 Storage jobs ready 阈值。

## Realtime 隔离实验

可选的事件日志、双实例预览、维护、恢复单例和中断处理见[现有集群操作说明](cluster-rollout.md)。手动实验脚本只用在一次性节点。

生产仍为跟随写主的单例。实验入口为 `cd scripts/k3s && python3 -B stage5_realtime_smoke.py`，仅使用内部 Docker 网络和一次性 K3s 项目。不要在用户项目运行。实验先退出单例，再启动无公网 Service 的两个独立 Pod。仅实验库以两条 Pod /32 TLS SCRAM 规则替换原应用网段规则。采用 PostgreSQL 节点发现、项目独立随机 cookie、双向 TLS 分布通信、SSL RPC 和相同区域。区域必须显式设置，参见 [官方区域成员逻辑](https://github.com/supabase/realtime/blob/v2.102.3/lib/realtime/nodes.ex) 与 [广播实现](https://github.com/supabase/realtime/blob/v2.102.3/lib/realtime/gen_rpc/pub_sub.ex)。停止探针后先排空非 CDC 所有者，再退出所有者，检查临时槽释放并恢复原规则和单例。禁止删除未知槽。

本机复用缓存镜像，在 K3s v1.35.2+k3s1 两个独立节点分段验证，未接入生产。Auth、Storage 固定双副本，跨节点刷新会话及对象字节 A→B→A 一致。注入两次压力采样后 Storage 实际变为 1，冷却期保持，实验中提前结束冷却后恢复到 2。保留 101 条订单，Functions 两个副本就绪。

Realtime v2.102.3 最初未设 REGION 时跨节点广播及在线状态未送达。指定同一区域后两个 WebSocket 客户端的心跳、私有频道、Broadcast、Presence 和 Postgres Changes 通过。每端收到一条对应的插入通知，观察窗口内无重复。两个实例各有 3 条 TLS Repo 连接，单租户，每种逻辑槽一个活动所有者。短时阻断两 Pod 间 TCP 时一次广播未送达，重启 B 侧 Realtime 进程后重新连接并按事件 ID 503 补读。撤权后两端新加入均被拒绝。应以数据库唯一事件 ID 幂等写入并补读，不能依赖广播必达。

恢复单例后实验逻辑槽为 0，登记的同步流为 1。实际数据库备份封存、归档摘要和升级前数据库校验通过。未重启整台 K3s 主机，未在双实例运行期间执行跨版本升级或异机恢复。双实例仅为实验，不能在现有项目直接放大 Realtime 副本。
