# K3s 计算节点弹性

P3 的 [HPA / KEDA](k3s-autoscale.md) 调整应用副本。P4 在请求量超阈值、HPA 要求更多副本且对应 Pod 因资源不足无法调度时才增加可调度节点。默认不启动控制器，也不购买主机。原有 Compose 和手工安装路径保持不变。

## 先用已有机器

1. 按 [K3s 离线安装](k3s.md) 用 join-agent 加入专用工作节点，使用唯一主机名和私网 IP。不要预先手工 cordon。确认应用可调度到这些机器，P2 固定放置约束不会被自动改写。部署 P3 并确认指标正常。
2. 在可信管理机使用具备读取跨命名空间 Pod、节点及应用指标、修改节点与应用 Pod 标注、创建 eviction 权限的专用凭据。首先只读检查。

```bash
node=./scripts/install-supabase-node.sh
app=(--namespace shop-prod --name shop)
args=("${app[@]}" --kubeconfig /etc/rancher/k3s/k3s.yaml)
"$node" k3s compute inspect "${args[@]}"
```

3. 用输出中的 cluster 和专用工作节点的 name、ip、uid 替换示例，保存到 /etc/sbi/pool.json。上下限统计整个集群 Ready 且可调度的节点，包括允许调度的控制节点。只在 workers 中列出无状态应用专用机器。保留足够的常驻容量以容纳最低副本。

```json
{
  "cluster": "replace-with-kube-system-uid",
  "minNodes": 1,
  "maxNodes": 3,
  "workers": [
    {"name": "worker-b", "ip": "10.0.0.12", "uid": "replace-b"},
    {"name": "worker-c", "ip": "10.0.0.13", "uid": "replace-c"}
  ]
}
```

4. 创建受保护的父目录 /var/lib/sbi。tick 会实际推进一轮，run 持续运行，二者使用同一独占目录。进程退出即停止调度，可用相同命令恢复。status 仅读取最近落盘状态。

```bash
pool=(--state /var/lib/sbi/shop-pool --policy /etc/sbi/pool.json)
"$node" k3s compute tick "${args[@]}" "${pool[@]}"
"$node" k3s compute status "${app[@]}" --state /var/lib/sbi/shop-pool
"$node" k3s compute run "${args[@]}" "${pool[@]}" --interval 15
```

默认连续 3 次扩容信号、12 次缩容信号，变更后冷却 300 秒。可选字段为 upWindows、downWindows、cooldown。采样间隔 5–60 秒。日志 active 是本轮动作前的值，desired 和 ready 合计 REST 与 Functions。控制器只在指标健康且副本降回下限后尝试缩容。优先回收后加入的云机器和列表尾部的备用机器，扩容优先复用已有机器。已有机器仅暂停调度，仍开机、仍可能计费。

控制节点、外部工作负载、持久数据、无健康同伴的副本及人工设置的调度禁用均受保护。遵守 Pod 中断预算。只有控制器自己暂停的节点可以恢复。排空遇阻时检查事件、同伴和调度约束，禁止手工强删 Pod 绕过检查。身份漂移或指标异常时检查 blocked 或 hold 的原因。单次操作可能跨多轮，pending 未清空时应保留原状态恢复。

## 可选阿里云按量机器

将 [ECS 配置和镜像准备](k3s-ecs.md) 的 ecs、join 合并进上述策略，另加顶层 maxMonthlyCents。凭据文件须归执行用户所有，权限 0400 或 0600。策略文件须归执行用户所有，禁止组和其他用户写入。仅在接受真实购买及释放费用和权限后，给 tick 或 run 额外传入 `--authorize-ecs <cluster 的实际 UID>`。控制器需有 kube-system 中读取和创建 sbi-compute-owner ConfigMap 及删除已释放节点对象的权限。

每个集群只运行一个管理进程。首次授权后会在集群写入不可变归属记录，与本地账本、应用和策略绑定。不要复制账本并行运行、删除归属记录或换新目录重试。迁移前停止原进程并核对云库存。创建回执不确定时复用相同操作号，30 分钟后停止自动重试，需人工核对。加入失败的机器可能继续计费，及时检查 SSH 信任、主机名、离线包及 K3s 状态。只对本账本创建的机器执行云释放，确认云端消失后再移除节点对象。

预算按 UTC 月、每台每次购买预占 744 × maxHourlyCents，释放不退回当月额度。新月首次购买前计入仍在册的机器。示例单价上限 115 分，允许两次购买需至少 171120 分。该规则限制控制器的购买决策，无法限制实际云账单。另设云侧费用告警。

## 阿里云单机起步策略

仅新建策略使用以下流程。已有账本绑定原策略摘要，不要就地改写。A 必须是集群唯一的 K3s server，Ready 且可调度，拥有可辨认的私网地址。首次启动可能先 Ready 后解除初始化污点。用 inspect 查看 schedulable，等待条件满足。以下 Bash 示例使用受保护目录和新文件。

```bash
umask 077
node=./scripts/install-supabase-node.sh
app=(--namespace shop-prod --name shop)
args=("${app[@]}" --kubeconfig /etc/rancher/k3s/k3s.yaml)
pool=(--state /var/lib/sbi/shop-pool --policy /etc/sbi/pool.json)
(set -C; "$node" k3s compute initial-policy "${args[@]}" > /etc/sbi/pool.json)
"$node" k3s compute plan "${args[@]}" "${pool[@]}"
```

初始策略使用集群 UID 和 anchor 的节点名、私网 IP、UID 绑定 A，默认 1–3 台，无付费配置。A 不得列入 workers。启用 ECS 时，在第一次落盘前按[阿里云适配器](k3s-ecs.md)补齐预算、凭据引用和加入策略。计划命令只读集群、账本和必要的云库存与报价，展示下一轮可能动作和购买预算预占，不累计采样、不创建目录、不发出购买或释放请求。首次预演在连续采样不足时会返回 hold。实际启动仍需单独授权。

```bash
"$node" k3s compute pause "${app[@]}" "${pool[@]}"
"$node" k3s compute status "${app[@]}" --state /var/lib/sbi/shop-pool
"$node" k3s compute resume "${app[@]}" "${pool[@]}"
```

暂停和恢复只适用于带 anchor 的策略。调度器使用同级 .scheduler 后缀目录互斥，暂停等待当前操作步骤结束后生效，重启保留。暂停期间不推进待处理操作，已购实例仍可能计费，应用 HPA 不受影响。恢复后保留原操作号、预占及冷却时间，重置采样窗口。若云端回执丢失，先核对库存，当前需求不支持时拒绝补发变更。不要删除或复制账本来绕过保护。

本地验证可在预载 rancher/k3s:v1.35.2-k3s1 的专用 Docker 引擎运行 `python3 -I -B scripts/k3s/compute_smoke.py`。它使用隔离的特权单节点容器，不访问云账户。购买及释放路径由 test_compute.py 模拟。

## 起步版双数据节点和独立仲裁

仅在新建策略时显式选择。单机默认值保持不变。A 和 B 运行 K3s server 与 PostgreSQL。W 仅作为第三个 etcd 投票成员，不注册工作节点，不保留数据库副本。临时节点 C 只承载无状态负载。

在 A 的 `k3s init` 或 `k3s elastic bootstrap` 和 B 的 `k3s join-server` 上都传 `--starter`。在已有 K3s 上仅生成起步版计算策略不会更改系统参数。该参数写入安装身份，重试时须保持一致。W 和临时工作节点不使用此参数。

两台数据机使用 22 秒的节点失联宽限期、2 秒检查周期和 4 秒的 kubelet 状态更新频率。K3s 服务设置 `GOGC=25`、`GOMEMLIMIT=320MiB`、`GOMAXPROCS=2` 和 `GODEBUG=disablethp=1`。Go 内存软目标可能增加垃圾回收的 CPU 开销。不要直接覆盖已有安装身份或账本。

新建起步版 Supabase 在复制身份中记录 `warm=true`。备库按任期命名，例如 `shop-pg-g1`。PostgreSQL 原地升主，备库使用 32 MiB 共享缓冲区并关闭 JIT，任期内保持这组参数。待机时 Pod 显示 `Init:2/3`，PostgreSQL 正常运行，`await-election` 等待控制器，应用容器尚未启动。根据 PostgreSQL 容器就绪、同步流复制和控制器记录确认备库健康。不要手工创建 active 文件。旧复制账本保留原路径和 18 秒超时。

预热模式使用 5 秒 WAL 收发超时。即使节点仍报告 Ready，三次主库探测失败、独立管理通道可用且指定备库断流并完成回放时也可申请隔离。网络抖动或 CPU 拥塞可能增加重连和误隔离。控制器必须拿到并复核旧主隔离回执，核对进程、任期、WAL 和持久化配置后再允许应用启动。探测超时本身不能授权升主。

1. 在只有 A 时执行 `"$node" k3s compute initial-policy "${args[@]}" --starter`，将输出保存到新的私有策略文件。确认 `starter=true`、`minNodes=2`、`maxNodes=3`。既有账本校验策略摘要，不能直接覆盖既有策略。
2. 使用新策略暂停计算调度。自行加入独立的 B 和 W。W 使用 K3s server 的 `--disable-agent --disable-scheduler --disable-controller-manager --disable-apiserver`。另行确认三个 etcd 成员都有投票权。仅凭 Ready 列表无法确认 W，缺少 W 时丢失 A 将失去多数。
3. 按下节 `bind-cores` 操作，数组只填 B 的 name、ip 和 uid。不要使用自动购买两台数据机的 cores 流程。使用 `k3s core-postgres` 时必须传 `--synchronous`，确认 B 已进入 quorum。Storage 使用独立共享 S3 后端。
4. 在能独立访问 B 和管理通道的位置运行唯一的 [常驻控制器](aliyun-elastic-single.md)，使用 `--fallback-kubeconfig` 和 `--management`。不可达的旧主必须能通过独立通道完成隔离并返回凭据。完全断电或通道同时失效时控制器会阻止提升。W 不负责隔离。网络恢复后控制器复核隔离凭据，在旧主新目录建备库，重新开启同步并确认追平。不会自动切回原主。
5. B 独立服务期间只有一份在线数据，再次故障可能丢失已确认写入。业务不能接受这一风险时应采用三数据节点方案。计算池仍要求保护节点健康后才允许云资源变更。Docker 演练使用本地扩缩容适配器，不解除云端保护。

[本地联合演练与限制](../audits/2026-12-17-starter.md)

## 三台核心机的计算回收保护

只适用于带 anchor 的单机起步策略。开始增加持久核心机之前，确认控制器没有待处理操作，暂停伸缩。初始机器以外的两个 server 必须独立于计算池。控制器观察到未登记的控制节点时阻止计算变更，不能将临时工作节点直接转为核心机。三台核心机计入节点上限，规划时须为临时节点留出额度。

两台新 server 都已加入后，用 compute inspect 对照独立主机清单核实身份。将两个新增节点各自的 name、ip 和 uid 保存为 JSON 数组，不能包含初始节点或其他字段。沿用现有策略和账本路径，以下命令使用本页的 args 数组。使用 sbi-compute.service 时将两处状态路径改为 /var/lib/sbi-compute/state。

```bash
pool=(--policy /etc/sbi/pool.json --state /var/lib/sbi/shop-pool)
"$node" k3s compute bind-cores "${args[@]}" "${pool[@]}" --cores /etc/sbi/cores.json
"$node" k3s compute status "${app[@]}" --state /var/lib/sbi/shop-pool
```

登记只读查询 Kubernetes，检查三个控制节点的身份、Ready 和 API /readyz，在本地账本保存保护记录，仍保持暂停。它不创建主机、不验证 etcd 成员投票权，也不配置数据库复制。重复登记相同节点不会增加版本。身份变化、成员缺失或出现额外控制节点会阻止后续伸缩。完成其他 HA 检查后才可恢复计算调度。禁止通过删除账本绕过保护。

独立 Docker 演练使用 `python3 -I -B scripts/k3s/elastic_core_smoke.py`，依次启动三个使用嵌入式 etcd 的 K3s server，验证过渡期间拒绝变更和登记后重新读取账本。

## 自动创建两台持久核心机

新命令 `k3s cores` 仅负责将带嵌入式 etcd 的单机控制面扩为三个 server。每次启动必须显式提供集群 UID。该命令会产生按量费用，首次执行前确认备份可恢复、三个可用区私网互通、额度和 SSH 主机信任。两成员阶段丢失任意一台都可能失去仲裁。尚未完成数据库复制、共享对象存储和流量切换时，应用仍存在单点。

1. 核对 compute inspect 的集群 UID、初始节点身份和私网 IP。核实云端初始节点可用区，控制器将其作为管理员声明使用。先排空计算池，再暂停计算控制器。策略不得包含手工工作节点，实际节点上限至少为 3，不能有未决操作或已登记核心机。使用与运行中的计算控制器完全相同的策略、应用、命名空间和账本路径。
2. 创建独立的 /etc/sbi/cores.json，文件仅允许管理员写入。顶层必须恰好包含以下字段。

|字段|内容|
|---|---|
|anchorZone|初始节点实际可用区|
|servers|两个完整的 [ECS 配置对象](k3s-ecs.md#策略片段)，只取各自的 ecs 对象。与初始机同地域、三个不同可用区，每台使用对应交换机。两个对象须使用相同的 profile 与币种。|
|join|沿用同一文档的 join 结构。server 必须为初始机的 https://私网IPv4:6443，tokenFile 指向可加入 server 的安全令牌，禁止使用仅允许 agent 加入的令牌。使用独立的 SSH 身份与主机信任文件。|
|maxMonthlyCents|核心机独立预算，至少为两个 maxHourlyCents 之和乘以 744。计算池面板中的预占不含此金额。该值仅限制创建时的预估成本，实例长期运行会持续计费。|

3. 使用有询价、查看实例及镜像、创建受保护实例权限的独立 profile。核心机使用 sbi-core-0 和 sbi-core-1 标签分别关联集群，创建请求开启释放保护。核心机流程不调用停止或删除接口。镜像须预置相同的离线包和安装器。新节点需要能访问控制面及 etcd 的私网端口。

以下示例采用 systemd 路径，变量沿用本页首节。只在已批准购买的环境执行。

```bash
pool=(--state /var/lib/sbi-compute/state --policy /etc/sbi/pool.json)
"$node" k3s compute pause "${app[@]}" "${pool[@]}"
"$node" k3s cores "${args[@]}" "${pool[@]}" --plan /etc/sbi/cores.json --authorize-cores "${CLUSTER_UID:?}"
"$node" k3s compute status "${app[@]}" --state /var/lib/sbi-compute/state
```

4. 中断时保留所有节点、策略与账本。用原参数重跑，先按原操作号和库存对账。创建意图超过 30 分钟且没有匹配库存时停止，必须人工核实云端实例和账单。SSH 结果不明时重新检查 Kubernetes 节点和原实例后再试。不得通过删除账本、变更标签或手工释放来重置流程。未完成时禁止恢复计算控制器。完成后仍暂停，核对三个节点、etcd 仲裁和数据层状态后再恢复。/readyz、节点角色与 Ready 检查不替代 etcd 投票成员检查。

本地执行 `python3 -I -B scripts/k3s/cores_smoke.py` 使用 Docker 内的真实 K3s server，模拟云接口和 SSH。它会丢弃第一个实例的创建回执和第二个节点的加入回执，每步从本地持久账本重新构造控制器。测试无需云授权。
