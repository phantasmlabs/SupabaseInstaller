# 阿里云自动部署方案

使用源码部署前，按[官方模板与离线构建](official-template.md)生成并携带初始化 SQL 和清单。

目标是一次授权后，用户只选择地域、部署布局、规格、费用上限及已有服务器（如有）。安装器负责发现、编排、验证和记录资源。使用已授权的阿里云 CLI 身份，不要求复制 RAM 策略或上传私钥。首次账号开通、权限委派、备案和计费确认仍由账号所有者负责。

## 两条路径

- 新建模式使用 ROS 资源栈创建专用网络、私网主机、安全组、存储和部署身份。首台机器运行 V3 single，ha 需要三台数据机和一台应用机，elastic 另加独立读节点。
- 接入模式只读核验同一账号下指定的 ECS，复用其地域、可用区、VPC 和交换机。保护原实例、磁盘、密钥和网络，新增资源与已有资源分开管理。遇到已有服务、身份冲突或无法确认归属时停止，不覆盖安装。
- 应用弹性使用独立 ESS 组，从零台开始。启动配置、规则和权限由适配器生成。数据库和原服务器永远不进入回收组。弹性读与应用容量分别管理。

## 实施和验收顺序

1. 只读发现环境、可用镜像、报价，输出可审阅计划。未确认时禁止创建资源。
2. 绑定账号、方案摘要和费用上限，幂等提交资源栈并跟踪进度。失败保留证据，避免重复购买。
3. 通过受信任的部署通道接入节点，复用 K3s 和 V3 安装器。生成工作节点专用密钥、最小权限、空伸缩组，核验后才允许另行授权弹性购买。
4. 本地先验证两条路径、重试、预算拒绝、原机保护和旧入口回归。真机逐阶段核对账单、入群、分流和释放，购买前通知。状态目录、凭据与备份独立保护。禁止自动销毁原机或数据。

本方案描述目标，实际可用范围及限制以文末实施记录为准。

## Installer 控制台

本地联调已通过，尚未用新控制台在真实账号上从零部署。原单机和 Manager 默认不启用云管理。

### 首次启动

管理机只需预先准备一次部署身份和安装环境。可复用已授权的阿里云 CLI profile，或在专用管理 ECS 上通过 `--role 角色名` 使用已绑定的 RAM 角色。后者由服务在私有目录内配置 EcsRamRole。运行时的 ESS 角色与部署身份分离。部署身份需要的能力见下文，连接成功仅确认账号和 ECS 查询权限，不能证明有权创建所有资源。临时凭证过期后仍需恢复有效身份。

源码启动需要已安装 Go、Node、工作区依赖和下文管理端工具。准备可信的 amd64 离线目录（含 workloads.tar）和发布时记录的摘要。设置好以下环境变量后，日常只需重复最后一行。不要将密钥放在参数或浏览器里。

~~~bash
export SBI_OFFLINE_DIR=/path/to/verified-amd64-bundle
export SBI_BUNDLE_DIGEST='<发布时的64位十六进制摘要>'
bash scripts/start-aliyun-console.sh --profile default
~~~

打开 http://127.0.0.1:18080/aliyun ，首次创建本机管理员后进入 **Alibaba Cloud**。可传 `--port 18081` 改端口。这个独立入口只绑定回环，使用私有数据库，不启动本地 Docker Provisioner。原单机项目继续使用原有 Manager。不要在多人不受信任的主机上预留未初始化的控制台。

1. 选择地域，点 **Connect RAM**。核对账号和 ECS 列表。重启后自动读取连接记录，每次写操作重新核对账号。断开只清除本地绑定，不撤销云端授权或停止计费。
2. Manager 仅允许已有 ECS 的单机部署，额外工作节点为零。已授权的部署角色还必须匹配目标实例。仅支持历史购机配置的身份显示只读清单。
3. 确认目标主机和项目后提交。历史购机计划不能从页面或 Manager 接口继续执行。CLI 独立管理资源栈与 ESS。
4. 安装完成自动巡检。点 **Check health** 更新节点、服务、数据库、连接池、HA 和 ESS 状态。**Restart REST** 二次确认后只滚动重启 REST。最近巡检带时间戳，页面刷新不重复执行云助手命令。已配置的本地计算策略仍在原项目页管理。远程升级、备份恢复和工作节点购买授权未合并进此页面。

默认账本在 `~/.sbi/aliyun`，可用 `SBI_CONSOLE_HOME` 指定。请独立加密备份整个目录，包括登录数据库、安装密钥、OSS 专用凭据及资源记录。已有本安装器 CLI 成功部署的项目，可在启动命令追加 `--ledger /原项目的私有状态目录`，可重复传入。保留原目录与原 profile，按账号和地域识别，复用同一把操作锁。不要复制账本并行运行。无安装记录的手工 K3s 集群不会自动接管或覆盖。

### 已有 Manager

在独立管理机使用 [systemd 示例](../../deploy/sbi-aliyun.service) 和 [Compose 覆盖文件](../../deploy/docker-compose.aliyun.yml)。服务示例使用专有非登录用户 sbi-aliyun，附加组 sbi-aliyun-console 的 GID 为 10001。若已占用，选择独立 GID 并同步修改两个文件。源码位于 /opt/sbi，服务用户需要读取离线包、运行 CLI，且 /usr/bin/python3 -I 能导入 oss2。/etc/sbi/aliyun.env 设置 SBI_OFFLINE_DIR、SBI_BUNDLE_DIGEST、SBI_RAM_ROLE。启动服务后再叠加 Compose 文件，仅挂载套接字目录。非 Compose 部署也可给 Manager 设置 ALIYUN_SOCKET=/run/sbi-aliyun/control.sock 和对应组权限。该接口可操作云资源，仅限受信任的私有管理员环境。不要将部署身份授予应用节点。

## 首版实现与入口

2026-12-18。入口为仓库根目录下的 `bash scripts/install-supabase-node.sh k3s aliyun`。这是新加的可选 CLI 流程，原 Compose、K3s 和 V3 命令保持可用。当前支持同一可用区的私网测试布局。跨可用区、公网入口、DNS 和证书仍需另行安排。

管理端需有 Python 3、OpenSSL、ssh-keygen、已授权的阿里云 CLI 配置及同一 Python 环境中的 oss2（含 AuthV4）。目标使用 Ubuntu amd64、云助手和 cloud-init。账号需有相应地域的配额与服务权限。计划阶段需要 STS 身份、ECS 查询及 ROS ValidateTemplate 权限。执行阶段还需要 ROS 创建和查询、模板所列 ECS/VPC、安全组、OSS、RAM 资源的管理权限、专用存储用户的 CreateAccessKey 以及 ECS 云助手运行和查询命令权限。使用可信部署身份，避免把部署权限给工作节点。

### 只读预览

下面两个方案任选其一。默认固定节点为 4 核 16 GiB 对应的 ecs.g7.xlarge、100 GiB ESSD PL1。未指定 zone 时新建选有库存的可用区，接入沿用原机。示例费用上限仅用于演示。

~~~bash
cloud=(bash scripts/install-supabase-node.sh k3s aliyun)
common=(--name shop --region cn-wulanchabu --origin https://shop.example.com --budget 500)
# 新建 1 台固定 ECS，准备容量上限为 2 的空 ESS 组
"${cloud[@]}" plan --state "$HOME/.sbi/shop-new" "${common[@]}" --mode single
# 或者接入已有干净主机，禁用 ESS 且不新增 ECS
"${cloud[@]}" plan --state "$HOME/.sbi/shop-existing" "${common[@]}" \
  --existing "$INSTANCE_ID" --mode single --max-workers 0
~~~

`plan` 只调用云端查询与模板校验，本地创建私有目录、节点密钥和计划。核对账号、地域、现有主机、nodes、attachProjectGroup、固定和满配成本、模板及摘要。预算为新增 ECS 的人民币分/小时，按原价与成交价较大值计算。峰值预估包含所有固定新增主机与全部可选 worker；不含原机、OSS、流量等其他费用，不构成账单硬上限。ha 固定 4 台，elastic 固定 5 台，接入时各少买 1 台。模式和性能边界见 [V3 最终方案](../supabase-v3.md)。

### 确认后部署

**以下 apply 会创建云资源并可能产生费用。** 仅在逐项审核和购机确认后执行。使用原状态目录，不能从脚本自动提取并代填批准摘要。按 [K3s 离线包说明](k3s.md)准备包含 [V3 所需镜像](k3s-v3.md) 的 amd64 归档。必须来自受信任的构建环境，离线包禁止夹带任何业务密钥。

~~~bash
"${cloud[@]}" apply --state "$STATE" --approve "$REVIEWED_SHA256" \
  --bundle "$OFFLINE_DIR" --digest "$TRUSTED_MANIFEST_SHA256"
"${cloud[@]}" status --state "$STATE"
~~~

- 首次提交前校验计划 30 分钟有效期、账号、安装器版本、费用、库存、镜像和离线包。接入要求原机运行中、单私网 IP、原先一个安全组。允许与普通 Docker 业务共存。已有 K3s 或管理目录、主机网络或特权容器、重叠挂载、K3s 监听端口及 NodePort 冲突、Pod 或 Service 网段重叠、无法读取本机 Docker 状态时停止。不会停止或删除原容器。部署后须再次核验原服务可用性。
- 接入保留原登录、原角色、磁盘和原安全组规则。若存在其他节点或 ESS，计划中的 attachProjectGroup 为 true，安装器通过 ECS JoinSecurityGroup 追加项目普通安全组并复查成员关系，允许同组私网通信。须确认此网络变更可接受。原机不作为 ROS 创建的 ECS 或 ESS 成员。
- 云助手通过临时内网签名地址下载白名单安装文件和离线镜像，校验 SHA256。各节点生成本机交付密钥，入群令牌和存储凭证用目标机公钥加密传输。对象存储使用独立 RAM 用户，密钥保存在管理端私有状态和主机私有目录，另需安排轮换。云助手可能留存命令记录，应保护访问权限。
- A 初始化 K3s，B/C 顺序加入控制面，应用与读节点作为 agent 加入。自动创建命名空间并运行 V3 计划和安装。HA watch 常驻 A，未配置独立带外隔离，A 整机故障不能承诺自动接管。共享 OSS 桶保留版本，部署包占用空间需纳入保留策略。
- max-workers 大于 0 时创建空 ESS 组、启动配置、单次 +1 规则、工作密钥和控制器角色，并复用现有 ESS 只读检查。计划中的 bindController 标记将专用角色绑定到 A。管理身份需要 ecs:DescribeInstanceRamRole、ecs:JoinSecurityGroup 和角色绑定权限。发现已有角色时停止。操作端下载并校验固定版本的 Linux CLI，随离线包分发。A 使用实例角色复核空组与报价，不使用管理端凭据。single 生成 /etc/sbi/aliyun/项目名/ess.json，其他布局只记录 ESS 清单。部署本身不执行扩容规则。
- `status` 仅报告本地账本。相同计划使用相同 ROS ClientToken 和已记录的栈 ID，已完成后重复执行返回原结果。提交结果不明时检查 ROS 事件，RAM 发钥结果不明时先核查密钥，禁止用全新目录重复下单。失败保留资源以保护数据，可能持续计费。另行核对实际账单、资源和备份，禁止随意删栈。

### 验证记录

本地模拟覆盖两种部署路径、三种布局、预算与审批拒绝、云端响应丢失、五节点命令编排、ESS 配置、OSS 和真实 OpenSSL 加解密。Docker 双节点回归覆盖原 V3 应用、连接池和持久数据。杭州 H 区单机实测已确认 RAM 报价、空组、负载触发购买与失败回收。首次连接新机私网 19443 超时后过早回收，已增加有限重试，签名不匹配仍立即拒绝。同机双 REST 副本的商品查询为 129 与 116，共 245 次，客户端零错误。第二轮自动购机用时 6 秒，签名核验通过，K3s 记录 NodeReady，但控制器首次检查发现节点尚不可调度，触发故障回收。云端释放用时 17 秒，成员和容量均为 0。控制器已增加最多 60 秒的同一节点调度等待，副本改由调度器按主机标签放置。

第三轮杭州 H 区实机通过。2026-12-18 13:03:12 至 13:03:18（北京时间）ESS 扩容活动成功，连续两个窗口达到阈值后约 72 秒 REST 就绪。12 秒采样主机和工作节点分别返回 125、129 次 HTTP 200，采样结束时累计 1,858 次正确商品查询，0 错误。停止测试流量并确认低负载后约 26 秒恢复单机，云端释放活动 13:04:52 至 13:05:09。复查容量及成员均为零，原节点 Ready，测试商品表和令牌均无残留。此轮覆盖一次性自动扩缩容流程，未验证长期生产流量下的常驻策略或全新账号从零部署。

### 单机 ESS 一轮验收

仅适用于 single、max-workers 为 1、已有本机 HTTPS 反代至 REST 服务、已安装 tcpdump 的环境。用 root 运行下列预检。它会生成短期入群令牌、创建并清理只含随机测试商品的表，通过 HTTPS 读取并校验数据。预检不会调用扩容规则。累计额度以分计，首轮为每小时报价向上取整到分乘 744，后续需在原账本上追加一次额度并重新授权。

~~~bash
dir=/etc/sbi/aliyun/shop
bash /opt/sbi/scripts/install-supabase-node.sh k3s v3-ess-cycle \
  --namespace sbi-shop --name shop --host shop.example.com \
  --policy "$dir/ess.json" --state "$dir/cycle" --authorize-ecs "$CLUSTER_UID" \
  --approve-total-cents "$REVIEWED_CUMULATIVE_CENTS" --check-only
~~~

只有单独授权购买后才能去掉 --check-only。应以独立系统服务运行，避免 SSH 中断。该命令为一次性验收，使用真实商品查询作为信号，不常驻监听线上流量。仅支持固定单 REST 副本、无其他 HPA 的单机验收布局。每 3 秒至少 30 次成功，还需 REST 实测 CPU 超过请求量的 70%，登记锚点 CPU ≥75% 或内存 ≥80%。要求 metrics-server 可用，至少两个独立窗口同时满足，重复采样不累计。只在身份核验后传输精简包。副本按原服务标签加入，按源 Pod 地址及 TCP 序号统计 HTTP 200 响应。停流后检查低负载，删除临时副本，排空并回收。异常清理不算正常缩容。若云端结果不明，按账本活动 ID 核对，禁止重买。

参考 [ROS 栈操作](https://help.aliyun.com/en/ros/api-operation-examples-stack-operations)、[追加安全组](https://help.aliyun.com/zh/ros/developer-reference/aliyun-ecs-joinsecuritygroup)、[OSS S3 接口](https://help.aliyun.com/zh/oss/developer-reference/use-aws-sdks-to-access-oss)、[ESS 伸缩组启用](https://help.aliyun.com/zh/ros/developer-reference/aliyun-ess-scalinggroupenable)。

## Manager 的区域连接和独立授权

管理机附加的实例角色只需具备现有区域 ECS 清单查询能力，并能扮演一个同账号专用角色。用以下命令分别生成三份文档。将环境变量设为账号数字、地域、实例角色名和新角色名。脚本只向标准输出写 JSON。

```bash
policy=(python3 scripts/k3s/aliyun_permissions.py --account "$ACCOUNT" --region "$REGION" --source "$SOURCE_ROLE" --deploy "$DEPLOY_ROLE")
"${policy[@]}" trust
"${policy[@]}" source
"${policy[@]}" deploy
```

- `trust` 仅放入新角色的信任策略。将 `source` 作为附加权限授予原实例角色，保留原有权限。将 `deploy` 作为权限策略授予新角色。此配置允许区域查询和预览，不授予云端资源写入。
- 按 [CLI 角色链文档](https://help.aliyun.com/en/cli/ram-role-credentials)安装支持 ChainableRamRoleArn 的 CLI。服务使用私有 HOME 中的 EcsRamRole 和独立角色配置，无需在浏览器填写 AccessKey。保留 `/etc/sbi/manager/inventory.env` 中的 SBI_REGION、SBI_RAM_ROLE、SBI_MANAGER_GID。另建 root 专有的 `/etc/sbi/manager/deployment.env`，写入 `SBI_DEPLOY_ROLE_ARN=acs:ram::<账号>:role/<新角色名>` 和 `SBI_CONTROLLER_ID=<管理机实例ID>`。部署完整 `/opt/sbi/scripts` 及 `/opt/sbi/scripts/k3s/supabase-init`，确保服务可读，备好 OpenSSL 和 ssh-keygen。
- 使用 `deploy/sbi-aliyun-regional.service` 替换原 inventory 服务，二者共用一个 socket，不可同时运行。重启后在 Manager 重新连接。若扮演失败、身份不符或 [ROS 模板校验](https://help.aliyun.com/zh/ros/developer-reference/api-ros-2019-09-10-validatetemplate)失败，保留原只读清单。成功连接后 `planOnly` 允许报价和模板预览。已有 ECS 可独立通过 SSH 接入，保留主机指纹校验。
- 仅在单独审核过部署权限的隔离环境开启 ROS 写操作。服务端同时指定 `SBI_ROS_PROJECT`、`SBI_ROS_TARGET`（指定外部 ECS ID 或明确填写 `new`）、`SBI_CONTROLLER_ID`、`SBI_OFFLINE_DIR`、`SBI_BUNDLE_DIGEST`，并安装支持 AuthV4 的 oss2。管理机不能作为目标。另行审计并授权模板中涉及的资源操作。连接成功只表示角色和模板校验通过，不能证明所有创建操作都会获准。执行前仍需核对计划、预算并显式批准。停用时移除 ROS 项目和目标两项设置、撤销写授权，重启并重新连接，保留私有状态目录。
- [ROS CreateStack](https://help.aliyun.com/zh/ros/developer-reference/api-ros-2019-09-10-createstack) 和 [云助手 RunCommand](https://help.aliyun.com/zh/ecs/developer-reference/api-ecs-2014-05-26-runcommand) 无法单靠项目名同时限定新栈与云助手命令的全部影响范围。管理机的项目限制仅作用于本服务，持有角色会话的其他进程不受此限制。共享账号请保留默认预览，勿授予任意 PassRole、角色管理或云助手命令权限。

### 历史 ESS 独立服务器模式（仅供核对旧账本）

此模式用于已经有 ESS 和专用私有桶的项目。安装器只运行一条加一台规则，核验活动、成员、私网地址和阿里云签名的 SSH 主机公钥，随后调用 DetachInstances 并等待成功。实例离组后继续计费，安装器才向它发送离线包和项目存储配置。它形成独立单机项目，不会成为管理机的临时 Worker。原有 ROS 和单机 SSH 模式仍可独立使用。

- 准备空的现有组，最小 0 最大 1、禁用期望容量和健康替换、唯一一条加一台规则、无定时任务和并行扩容控制器。配置使用指定私网交换机、安全组、密钥对和签名响应脚本。若有其他扩容流程使用同组，先协调独占的部署时段。该组的上限不包含已移出的服务器。
- 给独立部署角色追加该组 ARN 下的 ess:DescribeScalingGroups、ess:DescribeScalingConfigurations、ess:DescribeScalingRules、ess:DescribeScalingInstances、ess:DescribeScalingActivities、ess:ExecuteScalingRule 和 ess:DetachInstances。RAM 只能限定到组，执行前由安装器再检查规则和活动。不要授予账号级 RunInstances 或 RunCommand。存储用户只访问项目桶。完成凭据签发后撤销签发权限。
- 沿用区域服务，固定 SBI_ROS_PROJECT、SBI_ROS_TARGET=new、SBI_CONTROLLER_ID、SBI_OFFLINE_DIR 和 SBI_BUNDLE_DIGEST。通过 systemd LoadCredential 提供 project、login、storage 三个文件，分别是配置 JSON、现有组的 SSH 私钥和包含 AccessKeyId 与 AccessKeySecret 的专用存储凭据。配置 Environment=SBI_SINGLE_ESS=%d/project，确保服务仅有读取发布包的权限。项目 JSON 使用原 ESS 策略的 cluster、ecs、ess 以及 anchor.ip 对应的 anchorIp，另外填入 name、account、bucket、controller。不要将凭据放入仓库、命令参数或前端。
- Manager 已关闭这条购机路径。不要为添加应用节点启用以上购机授权。
- 若提交回执丢失，保留 base.json，检查 ESS 活动，不要删除账本或重复购机。离组失败禁止写入业务数据。已离组但安装未完成时，核对实例与磁盘后处理，不能依赖原组缩容回收。禁用时移除服务的项目凭据与写入模式配置，撤回该组授权并重启区域服务，保留部署账本。

参考 [执行伸缩规则](https://help.aliyun.com/zh/auto-scaling/developer-reference/api-ess-2022-02-22-executescalingrule) 和 [移出并保留实例](https://help.aliyun.com/zh/auto-scaling/developer-reference/api-ess-2022-02-22-detachinstances)。

### 项目内添加应用服务器

新项目与已有项目的扩容入口分开。Manager 不购买机器。独立 CLI 的云资源编排能力保留。

现有项目打开 **Project Overview → Add Server**，填写同一私网可达的干净 Ubuntu 主机，独立核验 SSH 主机指纹，按提示提交私钥。管理服务不将私钥写入入群账本。拓扑平时每 15 秒刷新，入群中每 2.5 秒刷新。离线节点保留记录，不计为可调度容量。

**Servers** 分别列出项目 K3s 节点、已部署项目及云端实例。杭州等已连接的区域服务在页面打开期间按需刷新 ECS 快照，支持按实例 ID、名称、私网 IP、状态和可用区搜索。清单显示范围取决于当前地域及 RAM 身份，显示在清单中不代表允许部署。查询失败时保留上次结果并标记提示。

在 **Servers → Alibaba Cloud** 中选一台运行中的专用空闲主机，点 **Join project**。核对当前项目、实例 ID、私网 IP 和 SSH 主机指纹。重叠地址、已入群节点、控制节点、停机实例和清单错误会阻止选择。选择实例只预填表单，点击检查指纹后才连接主机。云端显示为运行中不代表服务器没有其他业务。

### 在线退群和离线清理

在 **Servers** 或 **Project Overview** 中找到本项目在线应用节点，点 **Drain & remove**，核验 SSH 身份并提交本次凭据。确认后可关闭窗口并查看进度。管理端先检查项目标签、节点 UID、主机身份、本地卷和其他工作负载，再暂停调度，逐项迁移 REST 和 Functions。滚动更新保留副本数与 HPA 策略。只有剩余节点的服务端点就绪且目标节点已排空后，才会停止并禁用该节点的 K3s Agent。最后等待心跳停止，按节点 UID 和资源版本移除记录。该流程不支持控制节点和数据库迁移。

迁移失败时会尝试撤回本轮变更。停止失败时会尝试重启原 Agent，确认就绪后恢复调度。若已停用 Agent 但未确认记录移除，检查进度并用 **Retry removal** 复核，无需再次上传密钥。若 Agent 或调度恢复失败，请保留服务器和现场记录，先核对工作负载与节点状态。退群不会释放 ECS 或清空磁盘，服务器仍可能计费。退群保留安装文件，不能直接作为干净的新节点重复安装。

**Servers** 或 **Project Overview** 中，确认工作节点的服务器已释放后，点击 **Remove node → Confirm removal**。该操作只清理 K3s 节点记录。断网、暂时停机或云清单中查不到机器都不足以确认释放。服务会核对项目归属、节点 UID、私网 IP 和离线状态，检查 Pod、存储和部署依赖，最后按 UID 和资源版本删除。控制节点、在线节点、仍被应用放置策略引用的节点不支持此操作。

入群前检查工作负载、数据库连接预算和副本上限。准入后滚动分布 REST 和 Functions，按服务就绪端点核对覆盖的节点。原有 ClusterIP 分配新连接，长连接不保证精确均分。调度失败会尝试回退工作负载，已加入的服务器保留。数据库、对象存储和主从关系保持不变。

打开 **Project Overview → Autoscaling**，设定副本下限、上限（1～8）和 CPU 目标（30%～90%），点击 **Preview changes → Save and redeploy**。修改后重复这一步。依赖 K3s 的资源指标服务。每个应用独立扩缩，已分布的节点每台至少一个副本。入群时在上限内自动提高下限，若上限不足请先增加上限。关闭策略保留当前副本数。这里不会购买、释放 ECS，也不要求登录云控制台。

启用前按本机安装路径调整 deploy/sbi-project-servers.service、sbi-project-guard.socket、sbi-project-guard@.service。使用独立的 sbi-project-join 系统用户和同名组，允许读取安装代码和离线包。Manager 仅配置 PROJECT_SERVERS_SOCKET=/run/sbi-project-join/control.sock。guard 套接字仅允许入群进程所在组访问，按项目核验后提供节点清单、15 分钟入群凭据、带临时调度保护的节点准入。管理端不读取 kubeconfig。/etc/sbi/manager/join.env 中 SBI_JOIN_PROJECT、SBI_JOIN_NAMESPACE、SBI_JOIN_NAMESPACE_UID、SBI_JOIN_CLUSTER、SBI_JOIN_OPERATION、SBI_JOIN_SERVER 必须分别绑定应用前缀、命名空间及其 UID、kube-system UID、数据库部署的安装操作 ID 和控制节点私网地址。

入群服务通过 /etc/sbi/manager/inventory.env 读取 Manager 组号，通过 /etc/sbi/ssh-deploy.env 读取离线包路径及摘要。无需加载 ESS 密钥。保留旧 cloud 目录用于核对历史账单。
