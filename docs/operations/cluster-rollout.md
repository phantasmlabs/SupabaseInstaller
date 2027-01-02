# 已有集群的可选管理功能

升级 Installer 只更新管理程序。以下操作均需单独启用。先按 [离线升级说明](installer-upgrade.md) 确认版本、项目归属和备份。使用原受保护的项目管理环境，命令在对应发行目录的 `scripts/k3s` 中执行。不要在 shell 历史、参数、日志或 Git 中放入凭据。

| 变更 | 适用范围 | 不满足条件时 |
| --- | --- | --- |
| 告警、成员和 MFA | 受支持的 Manager，集群告警限绑定的 K3s 项目 | 保留原授权和通知配置 |
| 网络分批隔离 | 专用 IPv4 命名空间，已登记入口、数据节点与合法出站目标 | 保持当前规则，不套用其他项目的清单 |
| 计量升级 | 两台符合条件的计量主机，已登记双实例适配器 | 保留旧版，禁止借用数据库或见证节点 |
| 事件补读 | 已建立数据库身份标记的 V3 项目，业务端主动接入 | 保留现有数据表和频道 |
| Realtime 双实例 | 无见证且未启用接管的原始 mixed 双数据节点，需登记对等网络和事件补读 | 默认单例，不关闭现有接管 |
| [官方 Envoy 分批切换](stage4-gateway.md) | 受管理且有见证的标准 mixed 网关 | 保留原 Nginx、VIP 和证书 |

操作前以现有账本及独立保存的部署记录核实 `STATE`、`CLUSTER_UID`、`KUBECONFIG`、操作号与命名空间 UID。状态和工作目录使用绝对路径，独立私有目录为 0700，凭据与配置为 0600。预览摘要只对本次操作有效。遇到身份、所有者、修订、资源版本、同步流、控制器或备份冲突时立即停止，保留原件、候选和日志。不要为得到可用摘要而清空账本、重建资源、切主或关闭认证。

## 逐批隔离

先核对入口源地址、控制器和 CNI，确认已启用 NetworkPolicy 执行并限制 Pod 标签写权限。核对 Storage、SMTP、OAuth、Functions、Studio、Analytics、监控与复制的实际流向。以下为双节点宿主机入口的最小声明。启用选项前把对应的服务、端口、DNS 全部纳入审阅。

```json
{"ingress":"host"}
```

- `host` 需要登记的代理主机 IP。K2 双机不构成自动接管仲裁。带见证的标准入口用 `paired` 和实际客户端源 IP。不要转用公网 CIDR 或动态通配规则。
- `studio` 要求 `studioAPI` 与网关别名、节点地址一致。`analytics` 依赖 Studio。`redis` 只限已登记的带见证入口。`readers` 需要读副本清单、受审阅的表白名单和路由，停用槽位不会被启动。
- `storage` 使用 `{"host":"objects.example.org","port":8443,"ips":["10.20.1.5"]}` 这样的对象。必须匹配项目不可变 HTTPS 端点，IP 排序去重且与当前 DNS 完全一致。虚拟主机模式必须包含服务域名与实际桶域名的全部解析结果，不能只列服务地址。不会改桶、租户或文件。DNS 结果变化后停止。
- `edge` 接受公网 TCP 目标数组，例如 `[{"ip":"1.1.1.1","port":443}]`，只列出实际业务地址。访问本项目 HTTPS 入口使用登记的 `edgeAPI`。Auth 和 Functions 可分别重复指定 `--auth-https`、`--functions-https`。不要为未识别的应用或自定义网关放开全网。
- 已有双实例计量入口时声明 `meter`。先部署计量规则，再把必要方向合并进后端策略。标准的旧版完整隔离配置仍可通过适配器自带的增量审查接入。任何外来策略和未识别的特权工作负载都必须先解决归属。
- `realtimePeers` 只对审核过的 K2 mixed 项目开放 Realtime 实例间的 4369、6369、9100。Storage 只允许在 4000 检查租户。默认不会开启对等通信。

```sh
network_plan() {
  python3 -IB v3_isolation.py --state "$STATE" --authorize-cluster "$CLUSTER_UID" \
    --kubeconfig "$KUBECONFIG" --client-ip "$CLIENT_IP" --review "$REVIEW_FILE" \
    --journal "$PRIVATE_NETWORK_JOURNAL" "$@"
}
network_plan
# 核对 next、完整规则和 sha256 后只应用一批
network_plan --apply-next "$REVIEWED_SHA256"
# 需要撤回时重新查看当前 rollback 和 sha256
network_plan --rollback-last "$ROLLBACK_SHA256"
```

按需先处理计量、入口，再处理应用、Functions、数据库、监控和控制面。默认拒绝策略最后生效，撤回时最先移除。每批后核对已有读写、对象、函数、连接和同步状态，未通过时不可继续。若创建的响应丢失，人工核对实际 UID，禁止按名称自动接管。卷、数据、原有策略和未登记对象不会被删除。

## 现有双实例计量入口

升级包中的 `metrics-adapter/` 已含同架构二进制和基于 scratch 的 Dockerfile。验证发行清单后，在受信任构建主机上可执行 `docker build --network=none --platform "$PLATFORM" -t "$LOCAL_TAG" "$KIT/metrics-adapter"`。PLATFORM 必须与 release.json 的 platform 一致。按现有受信任镜像流程将镜像和可回退的原镜像准备到两个节点。adapterSHA256 只校验二进制，不能用作容器镜像摘要。

使用 [集群观测说明](cluster-observability.md) 中的构建方法，两个节点都要保留新旧镜像的完整仓库摘要。受信任的管理员先核实镜像来源。使用原 `SBI_JOIN_*` 环境和本机 K3s 配置。脚本不更改域名、业务 Service、Envoy 转发、证书和原 HPA 副本上下限。

```sh
meter_change() {
  python3 -IB demand_upgrade.py --confirm-operation "$REVIEWED_OPERATION" \
    --meter-node "$NODE_A=$UID_A" --meter-node "$NODE_B=$UID_B" "$@"
}
meter_change --action upgrade --image "$PINNED_IMAGE"
meter_change --action upgrade --image "$PINNED_IMAGE" --apply "$REVIEWED_SHA256"
```

升级先校验写主和凭据、计量 Service、APIService、证书、部署 UID、主机、镜像、角色与 HPA。先冻结两项 HPA 行为，补充命名空间内 PodMetrics 的 list 权限和指定 REST、Functions Deployment 的 get 权限，再滚动更新适配器。两个实例、业务样本及 CPU 样本均可核验后才恢复。CPU 单指标保持不变，旧业务双指标换为单个组合指标，保留原目标值。

中断后先查看 `meter_change --action finish` 或 `meter_change --action rollback`，核对账本和实际资源后在同一条命令追加 `--apply "$REVIEWED_SHA256"`。回退按原镜像、权限和 HPA 指标恢复。不能确认上一次操作是否落地、目标 UID 改变或有其他配置变化时停止，不自动重放写请求。

## 事件补读与 Realtime 维护

在 **Actions → Realtime cluster** 检查成员、事件补读和证书有效期。确认最近的联合恢复点和对等网络策略后，用 **Register event replay** 登记，再单独预览并确认 **Enable two members**。每次写入均需管理员密码和有效的一次性审批。原有自动接管、见证、已切主和带读副本的集群保留单例，禁止关闭保护来启用双实例。已绑定旧账本的项目 Worker 在变更后需按新修订重新核验和授权。

```sh
review_events() {
  python3 -IB realtime_events.py --state "$STATE" --authorize-cluster "$CLUSTER_UID" \
    --kubeconfig "$KUBECONFIG" "$@"
}
review_events
review_events --apply "$REVIEWED_SHA256"
```

仅在确认需要补读的项目执行。安装事务会新增私有 schema、表和两个 RPC。既有同名对象、身份不一致、额外授权和 RLS 异常都会阻止安装。安装器不会给业务表自动添加触发器。需要持久补读的业务应在同一数据库事务中完成业务变更和 `public.sbi_publish_event(recipient_uuid,event_uuid,topic,payload)`，重试须复用同一事件 ID 和内容。只有受信任服务角色可发布。不要在不受信任的客户端保存服务密钥。停用时停掉使用方并保留日志，不自动删表。

客户端使用本人会话调用 `public.sbi_read_events`。[补读示例模块](../../scripts/k3s/realtime_replay.mjs) 的 `recipientReplay` 接受 `client`、`project`、`recipient`、`load` 和 `commit`。先订阅，再在每次订阅成功、重连、收到通知以及业务主动刷新时调用 `sync()`。提交函数必须在同一事务中核对原游标，按事件 ID 去重，写入业务结果与新游标，成功才返回 true。处理退出时调用 `close()`。游标使用十进制字符串和上一事件 UUID。临时 Broadcast、Presence 仍可能丢失或重复。先前未写入日志的事件无法补造。

```sh
realtime_plan() {
  python3 -IB realtime_pair.py --state "$STATE" --authorize-cluster "$CLUSTER_UID" \
    --kubeconfig "$KUBECONFIG" --action "$@"
}
realtime_plan inspect
realtime_plan pair
# 核对本次预览并排空客户端后执行
realtime_plan pair --apply "$REVIEWED_SHA256"
```

每个动作先单独预览，再附加该动作的摘要。先准备对等网络和事件记录。要求原始主机和同步副本、已核验的镜像、证书、密钥、空闲资源、连接预算、零活跃客户端及正确的逻辑槽归属。切换会短暂关闭 Realtime 服务。程序先关闭路由，核对 EndpointSlice，按原节点跨机调度。对等凭据仅发往已登记的 Pod，恢复不会复用旧 Cookie。服务开放前检查 TLS、成员、租户、连接池、CDC 和 WAL。证书预留一天安全余量，按回执中的 expires 提前安排维护。

- `renew` 在凭据到期前排空并重新签发。用 `repair` 处理已登记主机上的成员替换。仅允许已证实原实例退出、替代容器尚未开放、旧 IP 没有遗留数据库连接且剩余成员的 CDC 归属可证实的情形。未知实例、共享 IP 冲突和额外连接都会中止操作。
- 双成员长期无客户端时，两个临时 CDC 槽可能先后退出。只剩一个槽时，原连接仍可能在退出，必须等两个槽都自然退出后才可唤起。若业务恢复使双槽重新就绪，直接复验原操作即可。持续单槽时保留现场排查，不要重置或删除槽。
- 轻量混合节点仅在原成员、容器和入口均未变、无需重建时，按两端各 384 MiB 可用内存检查空闲 CDC 唤起。两端 CPU 使用率均不得超过 75%。配对、替换成员或重建时仍须保留 640 MiB。唤起不能代替选举、事件投递和核账验收。
- 若选举基线或联合备份预检因双槽空闲退出失败，在带见证的混合项目中选择 **Actions → Resume idle CDC**，无见证时用 **Realtime cluster → Repair Realtime**。仅在预览明确显示原成员无需重启时，复核两台主机、事件日志和证书到期时间，再用管理员密码确认。复用现有 `realtimeRepair` 审批，成员、入口、数据库规则、租户和 Worker 回执不变。操作只对已核验且无客户端的原成员执行一次本地唤起，随后验证双槽归属、TLS、WAL 和端点。结果不明时先复查，禁止重放或手工建槽。恢复后重新运行原预检。空闲后可能再次退出，例行只读检查不会保活。
- 数据库和服务升级或回退前，先安排 Realtime 维护窗口并断开客户端。切换写库时，程序先备份当前写库并核对单例身份、连接和复制槽，受控停止单例，确认实例和服务端点已清空后才重启 PostgreSQL。数据库复验通过后恢复单例。停机和启动各自记录回执，失败补偿也按此顺序保护写库。写入回执不明或身份不符时停止，先核对实际资源与账本。
- 双实例项目会先排空 Realtime 并关闭入口。换版或补偿后，程序重新签发成员凭据，在内部启动租户的变更订阅并核对两个逻辑槽的归属和 WAL 进度，通过后才开放入口。成员故障后，业务客户端可重连到存活成员。替代实例仍需通过 `repair` 的独立审核。
- `maintenance` 排空并退到原单例，允许走已审核的服务版本升级或回退。完成后用 `resume` 重新核对、签发凭据并恢复双实例。
- `single` 返回原单例并退出该模式。禁止直接调整 replicas、清空账本、删除复制槽或重置业务消息。
- `recover` 仅处理已登记且中断的转换，目标为单例。未知阶段、替换过的 Pod、额外客户端、非预期 HBA 或槽归属冲突时停止。
- 联合备份对已安装事件日志的项目记录顺序摘要、收件人游标、权限和 RLS，隔离恢复须匹配。原有无事件日志的备份继续使用原检查。恢复副本不自动加入线上成员组。

## 在本机复核升级和回退

以下脚本只用于装有 Docker 和已核验离线镜像的实验机。从 `scripts/k3s` 运行，每次只运行一个。脚本创建临时内部网络、特权 K3s 节点、MinIO 和合成数据，结束时释放本次创建的资源。不要传入生产凭据或生产 kubeconfig。

- `python3 -B managed_runtime_smoke.py` 验证双节点的 Realtime 成员故障、存活成员接流、替代成员审核、服务升级和回退。检查真实订阅、原访问规则、用户函数、凭据和 HPA。
- `python3 -B worker_dual_smoke.py --election-only --idle` 使用双混合节点和独立见证。核对配对前后的配置摘要和原授权，等待 CDC 自然退出，验证缺槽时只读预检拒绝。双槽退出后通过原审批唤起，连续观察 120 秒，确认成员和签名链头未变，再验证选举及原会话。
- `python3 -B managed_reader_smoke.py` 验证原生 HA 的两条同步流与一个已登记的只读副本。检查升级和回退后的读路由、只读状态、镜像与副本身份，订单查询必须由主库处理。

控制器把 kubectl 缓存放在服务私有临时目录。旧版本可能在项目账本目录留下 `.kube/cache`。仅识别原有私有发现缓存和 HTTP 缓存，不读取其内容。若出现 `.kube/config`、链接、未完成的临时文件或其他未识别内容，保留现场并核对来源，禁止清空账本后重试。

## 独立监控

`manager_watch.py` 可部署在独立受信任主机。使用受保护的 0600 JSON 文件，状态放入服务账户独占的 0700 目录。所有密钥分别生成，不使用项目 JWT、Manager 主密钥、登录密码或彼此复用的密钥。

- `python3 -IB manager_watch.py serve "$WATCH_CONFIG" "$WATCH_STATE"` 只监听本机回环。配置含 `project`（Manager 的完整 ha.k3s- 项目标识）、`port`、`timeoutSeconds`（130 到 3600）、`incomingKey`、`outgoingKey`、`endpoint`（最终接收端的 HTTPS 地址）。由受控 TLS 代理仅转发 POST /manager-events。Manager 的签名目标设为此代理，签名密钥对应 incomingKey，同时启用心跳。接收器核对签名、项目、事件 ID 和时间，独立记录失联与恢复，向最终接收端重新签名。接收端按事件 ID 去重。
- 独立主机的探测配置含 `host`、`publicKey`、`identity`、`probeKey`。使用匿名公钥，禁止使用服务或用户令牌。identity 逐项匹配原账本的 cluster、namespace、namespaceUID、name、operation、keysUID。目标节点的信任文件只需要相同的 host、identity、probeKey。
- 每次由运维已有的安全传输通道把 `python3 -IB manager_watch.py emit "$PROBE_CONFIG"` 的标准输出送入管理节点的 `python3 -IB /opt/sbi/scripts/k3s/manager_watch.py accept "$TRUST_CONFIG"`。限制为固定接收命令，不授予探测机任意 shell。接收端从本地配置选择目标文件，拒绝跨项目、过期、重复和未来时间。建议 30 秒一次，超过 60 秒显示过期。该回执不参与接管或数据库身份判断。
- 外部探测请求只访问配置好的 HTTPS 域名的 /auth/v1/health，使用公共 API 密钥并校验证书。独立监控未配置时显示未知。部署 Installer 不会配置外部收件人、加入计划任务或开放公网端口。

### 独立项目的双入口和阿里云 NLB

仅用于使用独立控制套接字、配对控制器和项目专属 starter 目录的三投票人项目。主机仍保留原 443 站点。守卫沿用只读信任文件与专属目录映射，不得解除对共享 /etc/sbi 的隔离。部署前须核对两个数据节点的私网端口占用、入站来源、网络策略、镜像和容量。仅允许受审 NLB 转发及健康检查来源访问 TCP 19443 与 19404。18443 仅供两台代理访问 HTTPS 网关。不要对公网开放以上端口。见证机不承载入口 Pod。

1. 提供 root 独占的 0600 配置。identity 使用已登记的六字段恢复身份，system 使用登记的 PostgreSQL 系统标识，control 为 Manager 独立控制套接字，api 与 Manager HTTPS 域名完全相同。nodes 按原主、混合节点、见证顺序填写 name、uid、ip。vpc 填 VPC ID，zones 为两个不同可用区的 ZoneId、VSwitchId 对象。opaqueSHA256 填该 operation 的受信任密钥映射文件摘要，只有确认从未启用映射且文件确实不存在时才填 absent。不得复用另一个项目的映射。
2. 在受信任 Installer 包的 scripts/k3s 目录执行 `python3 -IB public_entry.py "$CONFIG"`。只预检。应用必须已有 Auth、Storage、REST、Functions 各自跨双节点的就绪端点。主机预检复验已授权 Worker 的作用域、签名链、套接字、网关预算和配置投影。单副本或旧 Worker 绑定不符时停止，禁止手改 Deployment、签名回执和授权头。记录模板和应用的变动会改变审核结果。
3. 核对后用同一配置及 `--approve "$REVIEW"` 存入独立目录，输出 ROS JSON，仅生成模板。不会购买资源、调整安全组或切换 DNS。已存在的不同绑定、证书和密钥不会被覆盖。证书续期须另行审核并协调两侧轮换，不能删除原文件强制重建。
4. 由 Manager 管理员在 Standard Elastic HA 确认部署。守卫核对原任期、凭据、应用及路由，按 B、A 顺序创建 HTTPS 网关，再创建两台 HAProxy。各自的 /paired 要求两台网关均健康，供部署验收使用。NLB 使用 /ready 判定单台代理仍有可用网关。后者检查 TLS 与未认证请求的 401，不能代替真实业务检查。
5. 仅在两侧直连、原认证、WebSocket 和业务验证通过后，另行审批 ROS 模板，核对地域、私网 IP、两可用区及费用。先验证 NLB 的两个健康目标和使用原 Host/SNI 的请求，再单独审批 DNS 变更。保留原解析及站点供回退。若云端资源不可用或任一身份有变化，停止切流。不得从入口健康推断数据库已完成隔离、同步或接管。Realtime 单实例仍须满足现有安全交接条件。

#### 本机入口验收范围

使用本机镜像执行 `python3 -IB public_entry_smoke.py`。脚本在独立的 Docker 内部网络创建三台 K3s 节点和集群外四层代理，按模板的目标、权重和健康检查参数转发。暂停原主节点后，要求剩余控制面 etcd 就绪、原节点失去 Ready、同一 HTTPS 域名通过 B 返回、有效和无效密钥分别得到 200 和 401，并且故障前后两次 Auth 健康探测的签名均通过。应用上游为确定性测试服务。该实验不测现有连接保持、数据库故障期间的写入可用性或云端实际切换时长。

#### 外部探测

可选模板 `deploy/sbi-external-probe@.service` 和同名 timer 放在集群外独立主机。每个实例使用 /etc/sbi-probes/实例名 下独立的 probe.json、identity（专用 SSH 私钥）、known_hosts（独立核验的目标指纹）、ssh_config（仅配置 Host receiver 及 HostName、User、Port）。文件由 root 独占，systemd 以凭据方式交付。不要使用运维登录私钥。

接收端另设受保护的信任 JSON，含上文 host、identity、probeKey 和独立 control 路径。只允许固定命令 `/usr/bin/python3 -IB /opt/sbi/scripts/k3s/manager_watch.py accept-project /受保护目录/信任文件.json`，由受限制的传输通道以 root 执行。禁止 shell、PTY、转发和调用者传参。确认绑定和指纹后才启用定时器。独立探测机不能访问集群凭据。管理节点失联时回执无法送达，必须依赖独立监测端记录失败，不能将缺失的回执解释为成功。

#### 已登记 Worker 的双副本调度

带独立见证的混合部署应使用已核验的当前安装包，逐个审批服务。用 `installer_worker.py place-dual --operation "$OP" --manifest "$MANIFEST" --role functions` 取得预检结果。核对服务、两台数据节点的名称、UID 和私网地址后，用相同参数附加 `--approve "$APPROVAL"`。可选角色为 rest、functions、auth、storage。见证节点不承载业务。不要在同一部署并行启用会改写副本数或调度策略的控制器。

调度变更沿用已签名的授权链，单独记录部署目标和源文件摘要，保持配置修订号不变。若响应丢失，使用同一安装包的 `installer_worker.py reconcile` 加原 operation 和 manifest 参数复验已完成的发布。该命令只在核对原授权、审批目标、当前路由及资产后补记回执，不重复发布。未确认或状态冲突时保留记录并停止。

Auth、Storage 的逐副本健康检查从管理节点直连核验过的 Pod 地址，要求 HTTP 200 并关闭连接。应用网络必须允许该私网路径。排空检查同时读取 TCP 和 TCP6，必须找到监听端口。仅 LISTEN 和 TIME_WAIT 可通过。若本机日志出现 `listener busy`，按服务、节点摘要及状态计数核对在途请求和上游连接池，不能据来源地址豁免探测流量。禁止强制断开业务连接、跳过采样或修改回执。

#### 带见证的 Realtime 成员变更和数据库选举

固定应用节点和选举产生的写主分开登记。启用双实例前需要当前版本生成的候选库启动命令、已登记的事件回放日志和成员专用网络策略。旧候选库无法持久化选举后的访问规则时，预检应拒绝启用。禁止手工替换候选库命令或扩大数据库访问网段。

已授权 Worker 通过主机上的独立审批绑定拓扑。使用当前安装包和同一项目标识执行以下步骤。

1. 执行 `installer_worker.py prepare-topology --operation "$OP" --manifest "$MANIFEST" --role pair`，核对操作和签名链头，再加 `--approve "$APPROVAL"` 保存预期变更。该操作不修改集群。随后通过原有集群入口审核并执行 Realtime 双实例部署。恢复单实例时改用 `--role single` 并执行相应成员操作。
2. 使用相同参数将子命令换成 `confirm-topology`，审核后附加本次审批值确认。它只写入本地签名回执，配置修订、函数、变量、租户和权限保持不变。新配对预先签认模板内 `realtime.databasePoolSize` 从 5 到 3 的变化，拆对为 3 到 5。其余配置必须完全一致，选举不允许池大小变化。历史回执沿用原签名和证据，不能用于授权新变更。旧审批不能重放。回执写入中断后再次执行确认预检，禁止重放部署。
3. 双实例运行时可提前用 `--role election` 准备下一次选举的基线。控制器独立完成隔离、提升、重建同步副本和应用重连。等待新写主完成同步验证并重新进入监视状态后，使用同一角色确认 Worker 交接。确认之前 Worker 拒绝不匹配的写操作。每次签名链头变化后需为下一次选举重新准备。无有效基线、跨多个任期或控制器实例变化均须停止，不能用现场状态倒签原基线。
4. 双实例禁止自动重建租户。两端进程、缓存、租户和 CDC 扩展必须一致。若成员丢失、证书失效、权限或身份冲突，保留原始记录并停止。不要重新登记未知成员或删除复制槽。

#### 选举期间的 Realtime 进程恢复

双实例的身份绑定到原节点、Pod UID、地址、容器 ID 和容器内的证书、私钥、分布式 Cookie 及 TLS 配置。数据库连接中断时，服务子进程退出后停在原容器内等待。仅当旧主隔离凭据、新主身份、选举记录、写入口、访问规则和事件回放日志全部核对通过，控制器才可给原成员发放本次选举的一次性恢复许可。恢复后复核两个成员、连接池、复制槽、事件流及服务端点。异常信号退出、容器重建、凭据变化或重复许可均须停止并保留现场。

旧版双实例没有上述进程监管和凭据指纹。升级前应先在旧版按审核流程排空并切回单实例。确认数据库候选节点兼容后，按新版本的成员变更流程重新建对。禁止从现场补签旧凭据。
