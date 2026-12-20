# 标准 Elastic HA 三节点实机验收计划

首轮实测见[杭州三节点验收记录](standard-elastic-ha-hz-20261220.md)。创建计费资源、购买服务器前先列明规格、价格、最大数量、时长、清理办法并取得确认。只使用隔离测试项目与测试域名。既有 TestServer、网站节点和其他业务主机不参加故障注入。

## 入口选型

[阿里云 HaVip 官方文档](https://help.aliyun.com/zh/vpc/highly-available-virtual-ip-address-havip)说明普通 VPC 终止 ARP，现有二层代理不能直接声明任意地址。杭州支持 HaVip，需先查账号配额。HaVip 公测无 SLA，只支持 IPv4 和单播。同一交换机内可绑定最多 10 台 ECS 和 1 个同地域 EIP。[EIP 绑定说明](https://help.aliyun.com/zh/eip/bind-an-eip-to-a-cloud-resource/)。

- 首轮验证固定公网 IP。预先申请一个 HaVip，绑定 A、B、C，再绑定一个独立 EIP。为现有 HAProxy 增加入站路径，先用官方单播 Keepalived 方案验证云端映射。让本机 HAProxy 健康检查参与优先级判断，C 优先。此模式停用现有二层通告代理，同一地址只能有一个选主机制。单独测代理退出但主机仍在线的情形。三机在同一交换机，不能据此宣称可用区容灾。
- 通用部署保留 HAProxy、HTTPS、数据库仲裁和控制器。支持二层通告的网络采用已验证的 Lease + ARP。其他网络可用独立 DNS 健康检查，在至少两个可从公网访问的入口间切换同一域名。需先准备两条独立公网路径和同域名证书，不保证 IP 固定。[DNS 切换和缓存说明](https://docs.aws.amazon.com/Route53/latest/DeveloperGuide/resource-record-sets-values-failover.html)。分别测权威记录、用户侧缓存和长连接重连。若必须固定 IP 又要跨可用区，评估上游多可用区四层负载均衡。
- HaVip 已有独立的单播适配，DNS 路线仍待接入。Manager 的 `entryVIP` 仅用于已验证的二层网络，不得将普通 ECS 私网地址、EIP 或任意空闲地址直接填入。云资源配置与数据库晋升权限分离。

## 建议资源

杭州同一 VPC、同一可用区、同一专用交换机，优先杭州 H，实际以两种规格在同一交换机所在可用区的库存及配额为准。按量付费 Ubuntu 24.04 LTS x86_64。建议先预留 3 小时验收窗口，超时停止并复核费用。

| 主机 | 建议资源 | 职责 |
|---|---|---|
| A | 2 核 4 GiB，100 GiB ESSD PL1 | 初始主库、应用、控制器、备用入口 |
| B | 2 核 4 GiB，100 GiB ESSD PL1 | 同步备库、应用、控制器、备用入口 |
| C | 2 核 2 GiB，40 GiB ESSD PL0 或可选同级盘 | etcd 见证、首选 HAProxy |
| 独立客户端 | 现有 Mac | 外网 HTTPS、WebSocket、延迟和数据校验 |

固定 IP 路线共用一个业务 EIP。管理、镜像导入及出网另核，优先现有受控管理通道和离线包。无可用通道时先补充预算。使用独立测试对象存储、备份和测试证书。公网仅测试入口 443。SSH 仅限管理源，集群所需 API、etcd、节点网络、私网网关及单播 VRRP 协议 112 仅限相应对端，实测安全组与主机防火墙。保留独立救援通道。暂停测试项目 ESS 购机，禁止触碰非测试资源。

## 顺序和判定

1. 先做无购机检查。核对 HaVip 创建权限、EIP、交换机、库存和单播条件，准备网关镜像、证书、备份与回退步骤。确认可用入口模式后再报价。若配额不可用，改评估 DNS 或上游负载均衡，重新确认成本。
2. 先验入口再装业务。外网 Mac 持续经同一地址请求测试服务，分别停 C 代理和整机，确认云端映射、实际响应节点及回切。入口无法接管即停测，不进入数据库破坏性演练。
3. 从 A 单机通过 Manager 加 B Mixed、C Witness，部署双 HTTPS 网关。检查真实 systemd 双控制器、三票、同步复制、证书、错误密钥拒绝、合法订单读取和 Realtime 重连。重复部署不得重建数据。
4. 逐项注入单一故障，恢复至健康基线再继续。停 A 网关、仅停主库进程、停当前控制器主机、暂停见证及隔离主节点网络。每项至少三次。外网探测间隔 1 秒，连续三次业务成功判恢复，记录最大中断、失败请求、控制器任期变化、首笔安全写入和旧主回归时间。入口目标 20 秒内，控制器目标 30 秒内，均为验收目标。
5. 每笔测试订单使用唯一幂等键，客户端记录已确认提交与结果未知的请求。逐笔对账，已确认丢失、重复订单和同时可写双主均为零。无旧主隔离证明禁止晋升。仅余一份数据时保持严格同步，允许阻塞写入，绝不以降低一致性换取恢复时间。控制器接管和数据库可写分别报告。
6. 健康基线恢复后按原商城请求比例，以 16、32、64 并发分别持续 10 分钟，记录成功 QPS、P95、P99、失败率、各机 CPU、复制等待和入口带宽。独立标明公网带宽或客户端瓶颈。验收后先撤销测试流量，按授权清理临时实例、磁盘、EIP、HaVip、临时规则和凭据，核对计费清单。

关联文档见[三节点架构](standard-elastic-ha.md)和[双端控制器](paired-controller.md)。

## P0 实测采样包

[standard_live.py](../../scripts/k3s/standard_live.py)只做只读探测和本地汇总。运行前确认三个节点及 Mac 时钟同步、测试项目和域名独立、当前云账号不允许创建计费资源。将输出保存在本轮专用目录，权限仅限操作人。测试凭据只交给已有压测客户端，采样器不读取用户请求、数据库业务表或 SQL 文本。

### 禁购和数据库健康

在 A 上使用实际项目绑定的安装账本、ESS 策略和 ESS 账本执行一次。通过后再带 `--duration 660` 持续采集，每 5 秒一轮。实际仅输出数据库活动会话、锁等待、IO 等待、同步复制等待和 WAL 回放差。执行器只运行固定的只读事务。每轮复核禁购、见证租约、主库身份、TLS 同步副本及持久化参数。首次还检查三票、集群身份与私网入口。检查失败退出非零，必须停止发压。该进程本身不会暂停 ESS 或停止其他进程。

```sh
umask 077
python3 -IB scripts/k3s/standard_live.py pg \
  --state "/var/lib/sbi/v3/$PROJECT" --kubeconfig /etc/rancher/k3s/k3s.yaml \
  --policy "$SBI_ESS_POLICY" --ess "$SBI_ESS_LEDGER" --duration 660 >pg.jsonl
```

没有部署购机控制器的专用实验机可将 `--policy` 和 `--ess` 两项一起替换为 `--without-controller`。仅当两种项目购机 systemd 单元均未安装且本地控制套接字目录不存在时通过。此检查不能证明云端或其他机器没有自动购机规则。另查 ESS、RAM 和其他调度源，未证实前不压测。已安装但停用的控制器必须提供有效账本，有待执行动作、项目不匹配或没有明确暂停或禁购标志时阻断。

### 资源和客户端

A、B、C 分别指定 `ROLE=a`、`b`、`c`，选择 PostgreSQL 数据盘或 C 的 etcd 所在物理盘和业务网卡。磁盘名使用 `/sys/block` 下的设备名，网卡名使用 `/sys/class/net` 下的接口名。以下采样器分别在各机的独立终端运行。Mac 的 edge 探针使用测试域名走外网，校验证书、无凭据应答 401 及受管网关标记，仅覆盖鉴权入口。

```sh
python3 -IB scripts/k3s/standard_live.py host --role "$ROLE" --disk "$DISK" \
  --nic "$NIC" --duration 660 >"$ROLE.jsonl"
```

```sh
python3 -IB scripts/k3s/standard_live.py edge --domain "$DOMAIN" --duration 660 >edge.jsonl
```

全部采样开始后 10～30 秒内，在独立 Mac 上按[持续压测说明](testserver-sustained.md)启动 `shop_mac.py` 和原安全监测进程。每档独立执行 600 秒，保留客户端标准输出为 `client.jsonl`。每次切换档位重新创建采样文件。商城操作保持 50% 商品、30% 订单读取、20% 下单。通过隧道的商城压测不能替代外网业务验收，另行执行已授权订单及 WebSocket 验证。通过已有安全文件通道收集各台的数字采样文件，在 Mac 同目录执行以下命令。

```sh
python3 -IB scripts/k3s/standard_live.py report --a a.jsonl --b b.jsonl --c c.jsonl \
  --pg pg.jsonl --edge edge.jsonl --client client.jsonl >report.json
```

报告按客户端时间窗裁剪样本，拒绝缺段、错误角色、提前停测及请求总数不一致。整机 CPU、虚拟化抢占、IO 等待和磁盘忙碌率为百分比，进程组消耗按逻辑核计算。网络为 Mbps，磁盘为 MiB/s，内存为 MiB。PG 等待值为采样瞬间的会话数，不能当成累计耗时。入口耗时为新 TLS 连接到收到响应头的毫秒数，含网络延迟。分别比较各档 QPS、P95、P99、失败率及各机均值和最差值，同时记录 Mac 的 CPU、带宽和适配器日志。报告不代替订单对账，故障注入期间另存失败日志，不将缺样窗口算作通过。

## 杭州 H 区购机前现场记录

以下为本次 Chrome 控制台询价快照，未下单、未锁库存。复测前重新确认权益配额、价格和库存。

| 角色 | 按量 x86_64 规格 | 系统盘（随实例释放） | 单台控制台报价 |
|---|---|---|---:|
| A、B 各一台 | ecs.u1-c1m2.large，2 vCPU 4 GiB | 100 GiB ESSD PL1 | ¥0.561/小时 |
| C 一台 | ecs.e-c1m1.large，2 vCPU 2 GiB，共享型 | 40 GiB ESSD PL0 | ¥0.136/小时 |

Ubuntu 24.04 64 位，均不分配实例公网 IPv4。三台含系统盘合计 ¥1.258/小时，按三小时估算 ¥3.774。业务 EIP、流量、管理通道、存储等另计，核对[按量 EIP 费用](https://help.aliyun.com/zh/eip/pay-as-you-go/)。C 为共享型，采样需关注 steal time，若入口成为瓶颈，先比较同档 U1 再判断数据库容量。

- 默认交换机可用，检查时剩余 4089 个 IPv4，子网系统路由可用，未见网络 ACL 绑定。与现有业务共用网络，不能把现有业务安全组当成测试专用组。正式故障演练建议单独规划交换机和安全组。只做隔离测试项目，不对原业务实施故障注入。
- 2026-12-20 杭州控制台复核，VPC 权益项 `vpc_whitelist/ha_vip_whitelist` 已审批通过，值为 1，18:33:05 生效，未显示失效时间。该值表示白名单开通，不能据此推断实例数量或 RAM 写权限。确认 HaVip、EIP 的操作权限和可用额度后再购机。
- 已核对云助手入口，实际管理链路须在新机创建后逐台验证，详见下文。实机只使用已核验的 Linux amd64 包，禁止混入 Mac 演练的 ARM64 镜像。地址映射、VRRP 收发和真实公网回切仍需实机证明。


## 单播入口与离线交付

1. 在仓库根目录执行 `bash scripts/k3s/standard_airgap/rebuild.sh` 可重新制作 Linux amd64 包。现成包在本机 `output/dist/hz-amd64`，不纳入 Git。版本为 K3s `v1.35.2+k3s1`。完整包含 18 个工作负载镜像。通过独立可信通道核对清单摘要后，执行下列校验。

   ```bash
   d="$PWD/output/dist/hz-amd64"
   (cd "$d" && shasum -a 256 -c SHA256SUMS)
   scripts/install-supabase-node.sh k3s verify --arch amd64 --bundle "$d/offline-amd64" --digest "$(cat "$d/digest")"
   ```

2. 混合与仲裁节点的精简入群包不含入口镜像。将已核验的 `entry-amd64.tar` 传到缺少镜像的节点，核对摘要后运行 `sudo k3s ctr --namespace k8s.io images import entry-amd64.tar`。检查三台均有 HAProxy 和 `docker.io/sbi/standard-havip:v1`。
3. 在云侧确认同一交换机内三台主机均已绑定同一 HaVip，地址未被其他服务占用。仅放行三台对端之间的单播 VRRP（IP 协议号 112），不要把 112 当成 TCP 端口。受信任项目 HTTPS 绑定中设置 `"entryHaVip":"<HaVip 私网 IPv4>"`，不同时设置 `entryVIP`。未配置时保留原部署行为。更换模式前先撤销旧入口并确认旧地址已卸载。
4. 由 Manager 在已受保护的三节点项目中部署 HAProxy。单播代理使用主机网络和 NET_ADMIN、NET_RAW、SETGID，不挂载 Kubernetes 令牌。仅 443 转发到本机 HAProxy 的 8443。健康探针经仅限本机端点的内部 Service 检测 8404，C 优先，其次 A、B。入口选举不具备数据库晋升权限。仅持有地址的代理报告 Ready。未持有者应是 Running，演练前核对所有代理均正常运行。
5. 本地运行 `python3 -IB scripts/k3s/standard_havip_smoke.py` 需要 Docker、同架构预载镜像及隔离的特权 K3s 实验网络。先用 `docker build -t sbi/standard-havip:v1 scripts/k3s/standard_havip_agent` 构建本机镜像。分别检查集群外 TLS、唯一地址持有者、C 代理停止与恢复。公网 EIP、VPC 映射、单播丢包和整机故障需另行实测。网络分区期间可能出现多持有者，不能用入口状态判定数据库主库。

## 本地验证记录（2026-12-20）

- Linux amd64 包清单 SHA-256 为 `a5a5b32ae3c9514aff67b52cde5723f6f7ece1eb2ef5f1ee17646a3801ce3267`，入口预加载包 SHA-256 为 `532e1cc879ec2d0bfda9196320b547d28798836f1e98f457448ba4efda601799`。重建后需重新核对。
- Docker 本机架构三节点演练，先停原主库，核对 101 条已提交记录，接管后新增第 102 条并在旧主回归后读取，含应用恢复共 49.6 秒。随后通过 Manager 项目执行器部署入口。关闭 C 上 HAProxy 后，6.4 秒时从集群外确认 A 独占原私网地址且 HTTPS 可读第 102 条。C 恢复后重新持有该地址。另停 A 的 HTTPS 网关，由 B 连续服务 8 次。两个故障分开注入。
- 测量包含轮询与验证时间，非连续停机时长。实验替换了宿主 systemd 状态和证书来源，没有调用云 API，也没有验证云端地址映射、EIP 或生产 x86 主机启动。


## 杭州 H 区购机前复核

本轮通过 Chrome 只读核对，未下单、未预留库存、未写云资源、未连接既有实例。控制台使用主账号。运行时不继承主账号权限，不向机器分发主账号密钥。

| 项目 | 本轮结果 | 落地时的检查 |
|---|---|---|
| ECS | 按量 Ubuntu 24.04 x64，无固定公网 IP，A/B 最小购买量 2，合计 ¥1.122/时，C 1 台 ¥0.136/时 | 询价无缺货提示，未验证实际交付。两种规格分单，先建 C 验证管理链路，再开 A/B，任一失败先核对实际资源，禁止自动补买 |
| 配额 | 杭州按量企业计算、共享入门各 1536 vCPU，均显示已用 0。H 区 ESSD 256000 GiB，需求 240 GiB | 购买前重新检查可用量、自动释放时间、三块系统盘随实例释放 |
| VPC | H 默认交换机可用，4089 个空闲 IPv4，系统路由表，无已绑定 ACL | 新建隔离测试安全组，不能复用或放宽原业务组。三台与 HaVip 在同一交换机。只允许测试对端单播，单独验证主机防火墙和 VRRP |
| HaVip | 除白名单外，配额中心 q_c5fkp8 显示已拥有购买特权 | 未执行创建、绑定、解绑、释放。不能据此认定自动化 RAM 身份具备写权限 |
| EIP | q_6arozx 已用 0/20。杭州 BGP 多线按量 50 Mbps 询价 ¥0.020/小时，出网 ¥0.800/GB | 仅 1 个 EIP，50 Mbps 为峰值。记录压测出口带宽，达到带宽瓶颈时不推断硬件极限 |
| 管理 | 已有私网实例云助手正常，未向其发送命令。Mac 有 OpenSSH 和 SCP，未配置阿里云 CLI | 新机先经云助手只读核对身份、私网地址、SSH 主机指纹及磁盘，任何一台不可管理就暂停，不触发故障 |

### 管理和释放顺序

- 计划使用云助手作为独立救援通道。先在 C 验证，A/B 到位后逐台验证。云助手控制台[发送文件有大小限制](https://help.aliyun.com/zh/ecs/user-guide/upload-files-to-ecs-instances)，不用于传大包。若已有授权的[会话管理转发](https://help.aliyun.com/zh/ecs/user-guide/perform-port-forwarding-by-using-ali-instance-cli)，优先经其传包。
- 无 CLI 身份时，另经授权后将同一个业务 EIP 暂绑 C，仅对 Mac 当前公网出口 /32 开放短期 SSH，核对指纹后经 ProxyJump 传包，不转发私钥。部署完撤销公网 SSH 规则并关隧道，解除 C 绑定，随后将 EIP [绑定到 HaVip](https://help.aliyun.com/zh/eip/bind-an-eip-to-a-cloud-resource/)。只向验收客户端开放 HTTPS。确认云助手仍能独立操作三台再开始故障演练。禁止用 HaVip 做 SSH 管理入口。
- 三小时按控制台报价估算 ECS 和 EIP 保有费约 ¥3.834，另计出网。建议测试预算 10 GB 出网，合计约 ¥11.834，未含对象存储等其他费用。按本机流量计数提前停测，流量估算不构成账单硬上限。
- 仅对新测试资源登记 ID 和标签。先撤流量，清理临时访问和测试数据，解绑并释放 EIP，解除 HaVip 的实例绑定并释放 HaVip，释放测试 ECS，逐项确认系统盘和专用安全组清理。实例定时释放不代替独立 EIP 的回收。任何未确认的释放都需列出并继续核查计费。
