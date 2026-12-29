# 阿里云 ESS 计算节点

适用于单台常驻 A 和 0 至 2 台无状态工作节点。A、数据库、见证和控制面均留在组外。扩容工作节点不会增加数据库副本。原有单机和直接 ECS 模式继续支持。其他云的托管伸缩组可实现 `scripts/k3s/scaling_group.py` 中的接口，还需要对应的配置校验、计价和镜像准备。

## 预先准备

1. 按 [ECS 工作节点准备](k3s-ecs.md) 配置私网、独立镜像、SSH 主机信任和离线包。仅在工作节点镜像中配置首次启动任务，在 cloud-init 写入本机实例 ID 后运行 `bash /opt/sbi/scripts/k3s/ess-worker-hostname.sh`。确认实例 ID 与 ECS API 一致，后续启动保留主机名。控制器在交付 K3s 令牌前检查远端主机名。禁止从运行中的 A 克隆镜像。
2. 管理员预建独立 ECS 伸缩组。初始和最小容量 0，最大容量 2，单一交换机，回收策略 release，关闭期望容量、自动健康替换、重平衡、预热和最大生存期。移除定时任务、报警伸缩和其他写入者。使用一条简单规则 QuantityChangeInCapacity +1。禁止在组内手动添加机器。组外操作可绕开控制器的预算和排空检查。
3. 固定一份生效的伸缩配置，单规格、按量、非抢占、无公网、无数据盘、单 ESSD PL1 系统盘、无 RAM 实例角色。配置实例标签 `sbi-managed-by=k3s-ess-v1` 和 `sbi-cluster=<kube-system UID>`。配置 ID、镜像、规格、密钥对和安全组须与本地策略一致。启用组前确认 ESS 服务关联角色可用。
4. 控制器使用专用 RAM 身份和阿里云 CLI，需有 ECS 的 DescribePrice、DescribeImages、DescribeInstances、DescribeDisks 读取权限以及 ESS 的 DescribeScalingGroups、DescribeScalingConfigurations、DescribeScalingRules、DescribeScalingInstances、DescribeScalingActivities、ExecuteScalingRule 和 DetachInstances（[RemoveInstances API 的 RAM 动作](https://help.aliyun.com/zh/auto-scaling/developer-reference/api-ess-2022-02-22-removeinstances)）。按各 API 支持的授权范围限定目标伸缩组。仅为该适配器无需授予直接创建、关停或删除 ECS 的权限。确保查询能看到组内所有实例。配置与规则由独立管理员管理。

## 空组调试与最小权限

首次调试不必创建实例。A 上安装阿里云 CLI 后，在仓库根目录用只读身份运行以下命令。将环境变量替换为当前的专用 profile、伸缩组 ID 和集群 UID。

```bash
CLUSTER_UID=$(kubectl --kubeconfig /etc/rancher/k3s/k3s.yaml get namespace kube-system -o jsonpath='{.metadata.uid}')
python3 -I -B scripts/k3s/ess.py --profile "$PROFILE" --region cn-wulanchabu \
    --group-id "$GROUP_ID" --cluster-uid "$CLUSTER_UID"
```

这条命令只调用 Describe 接口，不依赖申请预算、私有镜像或已有伸缩规则。退出码 1 表示获取到组状态并发现阻塞，退出码 2 表示参数或查询失败。即使组仍是 Inactive，也会继续列出配置和规则的问题。没有规则且容量、成员均为零时，输出 suggestedRule 供管理员核对。发现已有规则时不再推荐创建，只有唯一匹配的规则才输出 ruleAri。结果不会验证写权限、镜像内容、密钥或最终价格。

| 身份 | 本阶段所需权限 | 限制 |
| --- | --- | --- |
| A 上的只读预检角色 | 上述五项 ESS 查询和四项 ECS 查询 | ESS 使用 `acs:ess:<地域>:<账号>:scalinggroup/<组 ID>`。补充已有策略，保留原有读权限及保护 A 的拒绝条款 |
| 负责配置空组的管理员 | [ess:ModifyScalingGroup](https://help.aliyun.com/zh/auto-scaling/developer-reference/api-ess-2022-02-22-modifyscalinggroup)、[ess:CreateScalingRule](https://help.aliyun.com/zh/auto-scaling/developer-reference/api-ess-2022-02-22-createscalingrule) | 限定同一个伸缩组。配置权限与 A 的运行身份分开 |
| 已批准计费的运行角色 | 在只读预检角色上增加 ess:ExecuteScalingRule、ess:DetachInstances | 仅在预算和启用批准后配置，限定同一个专用组。禁止直接执行 ECS 创建和回收 |

以下参数供管理员在确认无实例、无伸缩活动之后核对。保留伸缩组停用状态。修改组参数时不能同时设置 DesiredCapacity。伸缩配置单独按上文准备，不能沿用 A 的管理权限、公网带宽或未安装离线包的公共镜像。

```json
{
  "RegionId": "cn-wulanchabu",
  "ScalingGroupId": "asg-replace",
  "DisableDesiredCapacity": true,
  "HealthCheckType": "NONE",
  "ScalingPolicy": "release"
}
```

创建 +1 规则只登记规则定义。不要在预检阶段执行规则或配置任何自动触发来源。若服务拒绝为停用组创建规则，保留停用状态，等待审批。登记后再次运行只读诊断，并将 ruleAri 写入本地策略。已存在多条或不相符的规则时，必须核对各规则及其触发来源，再决定使用哪个专用组。

## 策略与运行

在带 anchor、ecs、join、maxMonthlyCents 的 [计算池策略](k3s-compute.md) 顶层增加以下字段。保留 ecs 作为规格及价格校验基准，移除 ecsTemplates。以下均为占位符。

```json
{
  "ess": {
    "groupId": "asg-replace",
    "configurationId": "asc-replace",
    "ruleAri": "ari:acs:ess:cn-wulanchabu:1234567890123456:scalingrule/asr-replace"
  }
}
```

使用新集群的初始策略或在首次绑定控制器之前选择提供方。已绑定的策略有摘要锁，不能直接切换或删除账本。沿用 compute plan、tick、run 和原有显式集群授权。plan 不写云资源，只有达到扩容条件时才进入预算及组配置预检，不能据此判断写权限已通过。

控制器将操作标识持久化后调用 [ExecuteScalingRule](https://help.aliyun.com/zh/auto-scaling/developer-reference/api-ess-2022-02-22-executescalingrule)，用活动 ID 匹配自动创建的唯一成员。完成排空、身份与磁盘核对后，通过 [RemoveInstances](https://help.aliyun.com/zh/auto-scaling/developer-reference/api-ess-2022-02-22-removeinstances) 指定实例回收。成员和 ECS 都消失后才移除 K3s 节点。活动失败、库存漂移或 SSH 身份不符时暂停操作，保留日志、原策略及账本进行核对。禁止直接清空 pending。

本地单元测试使用模拟响应。上线前应在隔离伸缩组验证 CLI 字段、服务角色、镜像启动、主机信任、节点加入和定向回收。此次没有执行计费验收。

## 首次实机只读检查

1. [开通 ESS 与服务关联角色](https://help.aliyun.com/zh/auto-scaling/security-and-compliance/service-linked-roles)。控制器的 RAM 角色与 ESS 的服务关联角色用途不同。首次盘点可单独附加[乌兰察布只读策略](../examples/aliyun-ess-readonly.json)，保留原有 A 的保护策略。确定组 ID 后将 ARN 限定到实际账号和该伸缩组。查询拒绝不能视为伸缩组为空。
2. 创建工作节点配置和密钥对后，确认本机有完整策略及凭据。不要传入购买授权参数。使用控制器实际状态路径运行下列命令。没有历史状态时该命令不会创建账本。

```bash
bash scripts/install-supabase-node.sh k3s compute ess-check \
  --namespace shop-private --name shop \
  --kubeconfig /etc/rancher/k3s/k3s.yaml \
  --policy /etc/sbi/compute.json --state /var/lib/sbi/compute.state
```

此检查在没有业务负载时也会检查集群身份、剩余节点数、已有成员、凭据文件、组配置、规则、镜像、价格与本月预算。不会执行伸缩规则、加入节点或移除实例。成功不代表写权限已验证。正式扩容前单独核准费用和组 ID。

## 常驻容量观察与无购买演练

已部署的单机可先用观察服务判断何时需要新节点。服务以本地管理员的 K3s kubeconfig 读取状态，代码路径仅允许 Kubernetes GET，不会初始化云端提供方或写入购买账本。每轮检查集群 UID。使用受信任的安装目录，禁止普通用户写入。

```bash
set -eu
umask 077
install -d -m 0700 /opt/sbi/compute-observe /etc/sbi
install -m 0600 scripts/k3s/*.py /opt/sbi/compute-observe/
uid=$(kubectl --kubeconfig /etc/rancher/k3s/k3s.yaml get ns kube-system -o jsonpath='{.metadata.uid}')
test -n "$uid"
printf 'CLUSTER_UID=%s\n' "$uid" > /etc/sbi/compute-observe.env
install -m 0644 scripts/k3s/sbi-compute-observe.service /etc/systemd/system/
systemctl daemon-reload
systemctl enable --now sbi-compute-observe.service
journalctl -u sbi-compute-observe --no-pager -o cat -n 10
```

示例使用 shop-private/shop。其他部署需替换 unit 的 namespace 和 name。每 10 秒采样，preview 为 true 时，action 仅表示建议。独立观察器未绑定登记节点，只报告节点压力和调度失败等信号，不凭全局压力建议主动购机。已绑定的计算池按以下条件决策。

- 独立 KEDA 路径要求同一应用到达副本上限、全部就绪、Prometheus 与 HPA 均超过该服务阈值，且所有该应用副本实测 CPU 之和超过请求总量的 70%（沿用 Manager 默认 CPU 目标）。仅统计登记的锚点和工作机中可调度的节点，按可分配资源加权，CPU 至少 75% 或内存至少 80%。登记身份、应用归属或最近 60 秒样本不全时不触发。默认连续三窗，主动扩容至少两窗，每轮 Pod 与节点样本均须晚于上一计入窗口。单纯资源不足导致的 Pending 仍走原调度判断。
- 缩容要求两个应用回到最低副本，流量低于阈值的 35%，每个可调度节点 CPU 低于 35%、内存低于 60%，连续至少 600 秒。指标缺失、过期、所有权不稳定或存在正在退出的副本时保持 hold。
- 正式计算池策略通过顶层 `"proactive": true` 开启。未配置时沿用原策略。正式运行仍需单独授权、通过库存与预算检查。观察服务不承担调度和节点加入，禁止将预览日志直接作为购买指令。

## Ubuntu 26.04 旧运行时配置修复

仅针对已经安装旧版 sbi-k3s-runc 配置的主机。当终止 Pod 出现 FailedKillPod 且内核明确记录 cri-containerd.apparmor.d 拒绝 sbi-k3s-runc 的信号时，可运行 `sudo bash scripts/k3s/repair-k3s-runc.sh`。该脚本先备份与检查语法，再将当前固定版本 K3s runc 的可执行路径加入已有系统 runc 配置。容器默认配置继续 enforce。升级 K3s 或更新发行版 runc 配置时须重新核对路径和匹配关系。此脚本只迁移旧版配置，不自动接管未知配置。

验收时同时查看 Deployment、Pod 删除时间戳、宿主机 PostgREST 进程数、内核拒绝日志和观察服务的状态。目标副本数下降后，必须等旧 Pod 真正退出才能判定缩容成功。

## 公共镜像离线入群（乌兰察布实测）

除预制私有镜像路径外，ESS 支持固定版本 Ubuntu 26.04 x64 alibase 公共镜像。直接 ECS 模式仍只使用私有镜像。策略中的 imageId 必须与生效配置逐字匹配，控制器检查镜像所有者 system、架构、状态与磁盘映射。保持 User Data 为空，不继承密码。普通 ESSD 在未指定性能等级时按 [CreateScalingConfiguration 默认 PL1](https://help.aliyun.com/zh/auto-scaling/developer-reference/api-ess-2022-02-22-createscalingconfiguration) 处理，拒绝 AutoPL、额外预配置 IOPS 和突发参数。

- A 在 /opt/sbi 下准备 offline 目录及 scripts/install-supabase-node.sh、scripts/k3s/bootstrap.sh、scripts/k3s/bundle.py 和 scripts/k3s/ess-worker-hostname.sh。安装包须包含 workloads.tar。准备独立工作节点 SSH 私钥，配置好可信主机证书，或将 join.knownHosts 设为 `ecs-console`。令牌用有时限的 K3s agent 入群令牌，过期前轮换。不要把 server token 交给工作节点。
- 控制台公钥模式要求 [ecs:GetInstanceConsoleOutput](https://help.aliyun.com/zh/ecs/developer-reference/api-ecs-2014-05-26-getinstanceconsoleoutput) 读取目标工作节点的启动输出。只授予所需资源范围，并保护控制面。日志可能包含敏感信息。请求启用 RemoveSymbols，检查实例 ID，只有唯一完整 cloud-init 主机密钥块中的 Ed25519 公钥才可用于连接。未取得时保持 pending，禁止取消 SSH 校验。校验云端成员与本机 cloud-init 实例 ID 后，经内网传输并验证离线包，再发送令牌。丢失或截断的控制台日志需独立处理，不要重复触发购机。
- 已使用 sbi_private 单机隔离的 A 可选用 `compute.py run --manage-ess-peers`。首次安装时预先在 inet sbi_private 中创建专用 ipv4_addr 集合，flags timeout、timeout 30m，名称为 sbi_ess_ 加集群 UID 字节串 SHA256 的前 16 位小写十六进制。仅在 protect 链原拒绝规则前允许该集合从私网接口到 A 私网地址的 TCP 6443、10250 和 UDP 8472。其他服务保留原限制。配置需由主机管理员持久管理。该选项只原子更新集合成员，禁止复用其他业务的集合。每轮核验工作节点归属和 IP，回收后移除。控制器停机、暂停或云端核验失败超过 30 分钟时例外过期，恢复时须核验连通性。生产多控制面另行设计网络策略。
- 运行验收时保持单个账本。检查加入、节点 Ready、Pod 分布、实际连接、HPA 回落、连续低负载窗口、移除活动和 ECS 库存。客户端文件描述符上限须高于并发量。单轮压测结束后可能仍需等待数分钟的 HPA 稳定窗口及至少 600 秒持续空闲。缩容前确保临时授权覆盖回收周期。

## 单机冷启动验收入口

`scripts/install-supabase-node.sh k3s ess-cycle` 使用原有计算池策略、集群声明和账本，只运行一次由实际负载触发的扩容与回收。它用于限时验收。常驻观察器和普通 compute run 的行为保持不变。验收要求只有一个健康的 A，原伸缩组为空，maxNodes 为 2，minNodes 为 1，启用 proactive，使用公共镜像和 ecs-console。管理端为安装了 K3s 的 A，使用本机 kubeconfig，eth0 上有锚点私网地址，inet sbi_private protect 已保护 K3s 端口。执行前核实安装脚本、阿里云 CLI 和离线包均由受信任管理员提供。

显式参数 --approve-total-cents 表示这一次运行的累计预留上限，必须恰好等于当月账本已预留值加 744 倍每小时价格上限（分）。该值是保守的整月预留，实际按云账单计费。它可在操作者批准新一轮后覆盖既有月上限，仅对本次入口生效。禁止通过清账、切换身份或复制状态目录开启新一轮。已有活动、成员、暂停、撤销购买、动态限额、未完成的回收或重复使用旧额度均会阻止启动。

```bash
bash scripts/install-supabase-node.sh k3s ess-cycle \
  --namespace "$NS" --name "$APP" --kubeconfig /etc/rancher/k3s/k3s.yaml \
  --policy "$POLICY" --state "$STATE" --authorize-ecs "$CLUSTER_UID" \
  --approve-total-cents "$APPROVED_TOTAL" --check-only
```

预检会创建并回收 60 分钟有效的测试令牌和空的临时 nftables 集合，不执行购机规则。策略的 tokenFile 必须是受保护目录内尚不存在的专用路径。正式运行在确认费用后移除 --check-only。等待 armed 再发送负载。5 分钟内未触发时退出。控制器用 ECS 启动日志校验 Ed25519 公钥，按本轮 ESS 成员维护私网例外，回收完成后撤销例外及令牌。SIGKILL、机器断电或外部超时可能阻止清理，需核验组内库存、令牌、规则和账本。租赁期间云权限须持续有效。不可依据进程退出判断实例已释放。

可并行运行 scripts/k3s/ess-commerce-replay.sh，依次传入已有压测目录（含 run.py、seed.sql，父目录含 py/usr/lib/python3/dist-packages）、命名空间、应用名、控制器 JSON 行日志路径、未创建的私有结果目录。仅限独立测试项目。它在 armed 后执行首次阶梯，等待 joining-complete 且 REST 回到 1/1 后执行相同阶梯，并记录副本分布和 CPU。它不写 K3s 扩缩容配置，也不直接调用 ESS。

### 单峰冷启动与签名入群

在同一条 `ess-cycle` 命令末尾追加以下参数。压测目录必须是受信任的绝对路径，结果目录必须尚未创建。保留 `--check-only` 做预检，获得本轮费用授权后才移除。安装器启动一次商城阶梯，自动记录副本、时点和工作节点连接，不重复放量。

```bash
--fast --commerce-dir "$SHOP_DIR" --results "$NEW_RESULTS"
```

快速模式在启动压测前校验离线包，派生仅含工作节点所需镜像的包。两台计量代理合计速率连续三次超过 REST 副本上限乘每副本阈值，且同时主机 CPU 至少 75%，只唤醒常规计算池检查。仍须通过上述连续采样、应用和登记节点压力或有效调度失败判定，以及授权和预算检查。入群后若至少三个 REST 副本全部在 A 且就绪，尝试通过 Kubernetes Eviction API 腾出一个副本，由调度器重新安排。就绪及连接数不能直接推算订单占比。

可选的签名模式需要一次性配置空伸缩组。已有账本必须保持原策略文件不变，使用 `ecs-console` 的验收在预检和正式运行时都追加 `--signed-identity`，只允许签名核验。新建策略可直接设置 `join.knownHosts` 为 `ecs-identity`。确保工作节点安全组仅允许 A 私网地址访问 TCP 19443。使用单独获准修改目标伸缩配置的部署身份执行以下命令。运行期无需配置修改权限。

```bash
bash scripts/install-supabase-node.sh k3s ess-identity --policy "$POLICY" --apply-to "$ASC_ID"
```

省略 `--apply-to` 仅输出用户数据脚本，加 `--base64` 输出编码值。安装命令检查空组、配置 ID、公共镜像、标签和现有用户数据，拒绝覆盖其他脚本。写入后重新读回验证。仅限专用空组，配置期间暂停其他伸缩触发器。安装器不会修改安全组或运行购机规则。要恢复启动日志模式，先在空组撤销该脚本，再移除 `--signed-identity`。未带该参数的旧控制器会因脚本不匹配拒绝扩容。

新实例启动后短时监听私网端口 180 秒，只接受 A。使用 IMDSv2 获取带随机挑战及 Ed25519 主机公钥摘要的[阿里云实例身份签名](https://help.aliyun.com/zh/ecs/user-guide/use-instance-identities/)。A 校验固定证书、签名、实例 ID、私网 IP、地域和账号，成功才允许严格 SSH 连接。脚本不匹配或签名校验失败均不降级。须有 Python 3、systemd、cloud-init，A 须有 OpenSSL。证书轮换或响应窗口过期会阻止入群，务必监控租赁账本和云资源。该路径已测 A 本机签名，尚待跨机验收。

在单峰验收入口中，启用签名模式后若自预留起 300 秒仍未得到可信公钥，控制器仅在已经锁定本轮成员和 IP、未开始 SSH、K3s 仍仅有原始健康 A 时尝试回收，保留预留账本并将本轮判为失败。已开始部署或身份不明确的节点不走此路径。

单峰回放用 A 的时钟记录各并发档结束时间和 B 上 PostgREST 连接及网络计数。回收后检查商城阶梯、订单审计与 CLEAN，排除预热和卸压。至少两个采样区间需要同一进程在两个端点均有至少 5 条连接，收发各增长超过 16 KiB。此为网络活动证据，不提供精确业务请求比例。证据缺失时验收失败。独立两轮回放仍可用于观察预热后的容量，但不能代替同峰验收。

已有账本的常驻控制器和只读检查可在 `k3s compute run`、`tick`、`plan`、`ess-check` 使用同一个 `--signed-identity` 参数。签名模式下正在供给或等待入群时采用 1 秒轮询，其他状态继续使用原间隔。单次验收的快速触发和超时释放仍仅属于 `ess-cycle`。部署时同步更新 bootstrap.sh 与 bundle.py，避免旧校验工具无法识别私有副本选项。

## Manager 项目副本与 ESS 联动

项目服务模板通过 `--project-hpa ${SBI_JOIN_OPERATION}` 绑定项目安装 ID。该模式用 Manager 管理的 REST 和 Functions CPU HPA，要求主动扩容策略、独立 ESS 组和空的静态工作机列表。原有 KEDA 控制路径不带此参数。手工加入的混合节点受保护，不占用 ESS 付费工作机名额。

项目模板同时启用 `--db-aware-hpa`。主库连接池出现排队或窗口平均等待达到 2 ms 时，仅在有增长余量且能核验归属和采样的情况下，临时关闭 REST HPA 的扩容。副本上下限、缩容、Functions 和主备同步策略保持原值。连续两个间隔至少 5 秒、无排队且平均等待低于 1 ms 的恢复窗口后，控制器恢复原策略。只读 `plan` 加相同参数可检查 `restGrowth`。旧版服务需同时更新 compute.py、capacity.py 和服务参数，保留原有禁购开关。

若要加快 REST 扩容，可在原有 `--project-hpa` 和 `--db-aware-hpa` 基础上增加 `--fast-rest-hpa --interval 5`。保留既有禁购参数。写池健康、部署稳定、指标完整且仍有副本余量时，REST 实测 CPU 达目标值的 70%，或同一写池在 5～20 秒窗口内每秒新增至少 40 笔事务，均可提前调整扩容策略。事务增量是项目级信号，包含其他应用的事务。以 70% 目标为例，49% 只会把扩容稳定窗口从 15 秒改为 0、增长速率从每 30 秒一个改为每 15 秒一个。实际副本数仍由 Kubernetes HPA 按原目标决定。ESS 计数窗口至少间隔 15 秒。

若 HPA 更新遇到冲突，控制器仅在资源版本已变化、对象身份及配置未变且当前与期望副本数未变时重试一次。若副本切换期间暂缺指标，同一健康写库可沿用最近热样本最多 25 秒。写池排队时优先冻结增长，低负载时恢复默认参数。用 `plan` 检查 `restGrowth`。取消快速模式应先保留数据库保护，让控制器恢复默认策略并清除归属标记。

暂停或卸载控制器前，确认 REST HPA 的 `scaleUp.selectPolicy` 已恢复为 `Max` 且没有 `supabase-manager.io/writer-pressure` 标记。若状态为 `external`，请检查是否存在手工改动。暂停期间控制器不做恢复操作，重新启用后仅恢复自己标记且配置未被修改的对象。


- 在 Manager 设定两项应用的共同上下限。两台承载应用的主机至少需要两个副本，若要再加一台，两个应用的上限都必须至少为三。HPA 的 CPU 百分比相对于容器请求值。
- 只有应用到达上限，HPA 和对应 Pod 的新鲜 CPU 数据同时高于目标，且达到连续窗口要求时，才会请求增加机器。重复时间戳不会推进窗口。滚动更新期间或节点身份不符时暂停决策。
- 新机入群后自动更新应用调度范围和副本下限。两个服务都达到最低副本数且持续空闲，满足策略窗口和至少十分钟低负载后，控制器才会选择账本内的工作机。先迁出两个服务并确认就绪端点，再排空和释放。
- `plan` 用于只读单次检查。需要在持续流量下观察时，可给该控制器的 `run` 增加 `--no-purchase`。日志中 `requested=create` 代表需求已达门槛，尚未核价、预留或购买。此开关不阻止已有工作机缩容。若要求云资源完全不变，先核对工作机和待办均为空，且没有其他云侧触发器。
- 在主机本地运行 `python3 scripts/k3s/shop_profile.py --project PROJECT --duration 120 --interval 5` 可采集脱敏 JSONL。指定实际主库 Deployment 时用 `--db NAME`。对照主机 CPU、同步等待、连接池等待增量和应用副本时序，检查应用扩容是否把排队转移到了数据库。

### 可选的 REST 突发预热

`--prewarm-rest` 依赖 `--fast-rest-hpa` 和数据库保护。只在控制器刚切换到快速策略或解除写池保护、写池健康且最近 5～20 秒事务速率至少 40 笔/秒时，允许从配置下限额外启动一个 REST 副本。部署和 HPA 必须归属当前项目、现有副本全部就绪且还有增长余量。预览只返回 restPrewarm。实际修改使用 Deployment UID、资源版本和副本数的原子检查，冲突时不重放。后续由原生 HPA 决定副本数。此选项不修改副本上下限、CPU 目标、缩容窗口或 ESS 预算。
