# Supabase V3 部署简化计划

目标是安装 Manager 后，只选择部署模式、指定已有主机、检查计划并确认部署。保留单机和现有集群操作，延续 Project Overview 的组件和视觉样式。手动逐台添加、维护、扩缩容仍可独立使用。

## 部署约定

- Single Server 沿用现有单机安装路径，无需仲裁或云授权。
- Elastic HA 从已安装的 A 演进。B 为数据与应用混合节点，C 为仲裁与首选入口。已有 B 时只补缺少的步骤。A/B 采用同步复制，三票健康且旧主隔离条件满足后才允许自动接管。两份数据都应持久化，不能因部署超时降为异步。
- 主机由用户提供，可从清单选择或使用 SSH。验证主机指纹和项目归属后才能执行。私钥只在本次请求中使用，不写日志、任务记录或浏览器存储。预览与部署均不隐式购机、释放实例、改 DNS 或开通公网。
- 通用后端复用安装器、入群、受限执行器与部署账本。云适配层负责识别网络和授权，已有资源优先。公网入口、证书、对象存储、独立故障隔离有各自前置条件，缺少时明确告知，禁止把私网可用描述为公网验收通过。

## 优先级与验收

| 阶段 | 交付 | 验收 |
|---|---|---|
| P0 | 统一安装与演进入口，收编实机临时脚本承担的编排 | 从单机到混合、仲裁、控制器、双网关及缓存有可追踪的正式路径，第二次执行不重复创建资源 |
| P1 | Manager 一键部署、阶段进度及错误定位 | 一个计划选择两台已有节点，确认后顺序执行，显示已完成和阻塞步骤，保留分步操作 |
| P2 | 环境、网络、镜像与权限预检 | 提前识别缺少资源、路由、证书和容量，云端变更独立授权 |
| P3 | 断点续装、恢复与回滚 | 核实实际状态后重入，禁止自动破坏已有数据，不能安全回退时停止并说明 |
| P4 | 升级、备份及运维 | 从同一项目执行和查看结果，验证恢复点及回滚边界 |

## 验证分层

本地 Docker 三节点先验证真实 K3s、PostgreSQL、应用分布、仲裁、入口鉴权与缓存。明确列出替换的宿主机接口。实机另验 systemd、SSH、云网络漂移、断电及公网压测，计费前通知并取得确认。参考[标准架构](standard-elastic-ha.md)、[实机计划](standard-elastic-ha-live.md)和[首轮复测](standard-elastic-ha-hz-retest-20261220.md)。

## 完整部署包

标准发行物是 `sbi-linux-amd64.tar` 和外部 `.sha256` 校验文件。包内已有静态 Manager 二进制及内嵌 UI、K3s 运行时、19 个工作负载镜像、SQL、服务模板及安装器。通用 VIP 和阿里云 HaVip 驱动随包提供，仅在配置已预留地址后启用。镜像、Manager 与安装器在同一构建中固定，主机需预装系统工具，部署时无需联网拉取容器镜像。

[完整安装说明](../../scripts/k3s/standard_airgap/README.md) 包含解包、文件准备和运行命令。首次安装只需在 Linux amd64 + systemd 的 A 上解压到新的 `/opt/sbi`，配置已有 S3、业务域名和 HTTPS 证书。以 root 身份运行以下命令。

```bash
cd /opt/sbi
args=(--project shop --namespace sbi-shop --project-origin https://shop.example.org
      --s3-files /etc/sbi/shop/s3 --entry-config /etc/sbi/shop/entry.json)
./install.sh --check "${args[@]}"
./install.sh "${args[@]}"
```

预检覆盖摘要、镜像清单、证书、项目归属、已安装的 K3s 身份、主机工具、私网、端口与分挂载点磁盘预算。CPU 和内存提供建议值。部署后 Manager 默认仅监听 127.0.0.1:18080，通过 SSH 转发后在浏览器初始化管理员。首次部署会自动绑定本项目。已有管理实例和自定义端口请先检查归属及端口冲突，禁止覆盖已有管理库。独立模式使用项目执行器验证就绪状态，不要求单独的 Provisioner。原全功能 Manager 仍沿用自己的依赖检查。

如果管理服务启动或就绪检查失败，安装器尝试恢复入群服务原来的启用状态和配置文件，并撤回本次新建的 Manager 服务。K3s、数据库、项目账本、Manager 加密文件及管理库保留，排除失败原因后按相同参数重试。此过程不将数据库恢复到过去的时间点，不对已入群的有状态节点进行破坏性撤销。

## P0 操作指南

已有 V3 单机且已配置下述入群服务和项目证书时，直接进入 **Project Overview → Standard Elastic HA → Set up Elastic HA**。从清单选择已有的 B 和 C，或填写私网 SSH 地址。逐台核对 Ed25519 主机指纹，选择各自的私钥，检查预览后一次确认。已有健康同步混合节点时仅选择 C。部署执行期间可关闭对话框，回到概览查看任务。保留原来的 Add Server 手动入口。

每个标准入群服务绑定一个项目。Manager 的项目 ID 为 `ha.k3s-<operation>`，需能访问 `PROJECT_SERVERS_SOCKET=/run/sbi-project-join/control.sock`，集群和命名空间必须匹配。已有 Manager 的管理员身份、项目注册、单机 Docker 安装和其他项目不做自动替换。普通 Docker 单机需先按 V3 迁移流程迁入 K3s。

### 已有 Manager 或分离式安装器

使用已有 Linux amd64 服务器和已验证的发布包。构建机运行 `bash scripts/k3s/standard_airgap/rebuild.sh` 生成安装器、离线镜像、摘要和校验清单。生产机校验可信来源及 SHA256 后，在空的 `/opt/sbi` 解包 `standard-installer.tar.gz`，目录归 root 所有。不要直接覆盖旧版本。假设离线目录和摘要已放到 `/srv/release`，以 root 运行以下命令。

```bash
/opt/sbi/scripts/install-supabase-node.sh k3s standard \
  --project shop --namespace sbi-shop --project-origin https://shop.example.org \
  --bundle /srv/release/offline-amd64 --digest "$(cat /srv/release/digest)" \
  --s3-files /etc/sbi/shop/s3 --entry-config /etc/sbi/shop/entry.json
```

- S3 目录包含 `GLOBAL_S3_ENDPOINT`、`GLOBAL_S3_BUCKET`、`REGION`、`AWS_ACCESS_KEY_ID`、`AWS_SECRET_ACCESS_KEY` 文件，每个文件仅一个值，无尾随换行。可选 `ca.crt`。均由 root 持有，权限 0600。
- `entry.json` 最小示例为 `{"api":"https://api.example.org","tlsDirectory":"/etc/sbi/shop/tls"}`。提供匹配的 `fullchain.pem` 与 `privkey.pem`。指定目录时安装器复制到项目专用路径，禁止覆写不同内容，证书轮换另行管理。首次不传入口配置可以保留单机，但一键演进前须补齐。
- 可选 `entryVIP` 或 `entryHaVip` 只能选一个已预留的私网 IP。默认仅部署集群内入口。配置 `cachePublicTable` 时需已有允许匿名读取且符合[缓存约束](standard-elastic-ha-cache.md)的表。默认不缓存业务数据。
- A 的私网子网用于约束 B、C 的入群范围。需要网络可达、主机名和主机指纹各不相同，以及足够的内存与磁盘。使用已有网络授权时需检查计划中的规则变更。缺少相应权限时不自动扩大授权。

### 同一流程的命令行入口

在 A 准备 root 持有的 0600 文件 `/root/ha-targets.json`。本地私钥文件也需 0600，使用绝对路径，不经命令行传递私钥内容。替换示例指纹后运行。

```json
[
  {"role":"mixed","host":"10.0.0.12","user":"root","port":22,"fingerprint":"SHA256:REPLACE_B","keyFile":"/root/b.pem"},
  {"role":"witness","host":"10.0.0.13","user":"root","port":22,"fingerprint":"SHA256:REPLACE_C","keyFile":"/root/c.pem"}
]
```

```bash
/opt/sbi/scripts/install-supabase-node.sh k3s deploy-ha --project shop --targets /root/ha-targets.json
/opt/sbi/scripts/install-supabase-node.sh k3s deploy-ha --project shop --targets /root/ha-targets.json --apply
```

默认只创建预览，预览会使用 SSH 检查两台主机。加 `--apply` 会重新预检并执行，涉及自动配置私网规则另需 `--approve-network`。两个入口共用同一项目任务，避免同时提交计划。已完成 B 时移除清单中的 B 再执行。中途停止后检查成员、同步状态和失败阶段。入口失败时使用原有入口部署操作重试，不删除已加入节点或重建数据库。已提交请求超时不表示后台任务已停止。

### 本地验证

运行 `python3 -IBu scripts/k3s/standard_deploy_smoke.py`。使用隔离 Docker 网络和本地镜像，真实运行 K3s、数据库、应用及入口。Docker 启动节点替代 SSH 传输，容器内 kubectl 替代宿主 kubeconfig，模拟 systemd 生命周期并调用真实控制器协调逻辑。项目首次安装使用实验环境的域名映射。Manager API 与 UI 通过各自的回归测试覆盖。实际云主机 SSH、systemd 权限隔离、浏览器到生产服务的完整链路及公网漂移需另外验收。

### 分离式安装器验证记录

本机 Docker 内运行三台 K3s v1.35.2+k3s1 节点，A、B 各限 2 核 4 GiB，C 限 2 核 2 GiB。B 使用实验环境的紧凑配置。三台共享物理机，结果不代表生产吞吐量。

| 检查 | 本轮结果 |
|---|---|
| 首机与重入 | 正式安装函数初始化后再次执行，返回同一项目记录 |
| B 入群 | REST、Functions 在 A 和 B 均有就绪副本，同步备库读到 101 条订单，无仲裁时未启用自动接管 |
| C 入群 | 见证心跳与自动接管就绪检查通过，备库读到 102 条订单。未模拟数据库主机断电 |
| 双 HTTPS 网关与 HAProxy | 入口可重复部署，缺少或伪造凭证的请求被拒绝。16 个冷缓存请求两端各 8 个，1 次回源、15 次合并 |
| 数据一致性 | 回滚不破坏已有命中，增删改及清表后缓存失效，RLS 与撤权没有泄露缓存结果 |
| Redis 故障 | Sentinel 约 8.8 秒完成切换，旧主回归为只读副本。双实例不可用时绕过缓存，恢复后重新命中，三个 Sentinel 均恢复健康 |
| 离线发布 | 用已有 amd64 离线包实际派生并封装 SSH 传输包，B 为 1472 MiB，C 为 303 MiB。通用 VIP 新镜像需要重新构建整套离线包 |

本轮验证了首机函数、Manager 后端使用的分阶段编排、受限执行器及真实工作负载。CLI 和 Manager 共用 Unix socket 的测试使用模拟主机，未从浏览器对真实 SSH 主机发起部署。运行时无需另写临时安装脚本。原分离式安装器不内置 Manager 或离线镜像。上文的完整部署包已整合两者，两种方式均不分发用户证书或凭据。

### 完整包复现方法

构建机已有固定版本的 amd64 镜像包和单独的通用 VIP 镜像时，可通过下列命令离线重建。源目录需包含 `offline-amd64/` 和 `digest`，输出目录应无同名包。若源包已包含通用 VIP，移除 `--vip` 参数。构建机需具备前端和 Go 的依赖缓存。

```bash
python3 -IB scripts/k3s/standard_airgap/full.py \
  --source output/dist/hz-amd64 --output output/dist/new-release \
  --vip output/dist/standard-full/vip-amd64.tar
python3 -IBu scripts/k3s/standard_full_smoke.py output/dist/new-release/sbi-linux-amd64.tar
```

本地演练必须使用可信包及可信校验值。脚本会解包、导入包中代码并运行隔离的特权 K3s 测试容器。需提前准备 K3s v1.35.2、应用及数据库本机架构镜像、`sbi-cold-ssh:lab` 和测试 S3 服务镜像。管理端运行包内 Linux amd64 程序并通过 HTTP 初始化和登录。测试调用 Project Overview 使用的计划、确认和状态接口。SSH 传输使用每轮生成的临时密钥并从 Docker 节点独立读取主机指纹。

实验宿主是 ARM64 Mac。测试端在集群启动前生成两个真实 amd64 角色包。目标服务器通过 SSH 流式接收并校验摘要后，先结束 SSH 引导环境的网络连接，再让同 IP 的 ARM64 K3s 运行时接管。模拟的宿主执行器仅负责 Docker 节点启动、控制器生命周期和受限命令转接。此演练不能替代三台 Linux amd64 主机实际安装、systemd 服务启动和断电复测。

### 完整包联合验证结果

对 SHA256 为 `df4a05199c8e95522361c2e2a9220bfd468b54a559bf7c98f911773617169c15` 的发行包从空集群运行上述演练，最后一次运行退出码为 0。包内 Manager 经 HTTP 完成初始化、登录、项目就绪、双节点预览、确认部署和阶段轮询。状态依次为 `mixed → witness → entry → complete`。

- 单机重入未新建项目。B 和 C 分别完成 SSH 指纹与角色包摘要核验。两阶段备库分别读到 101 和 102 条记录。仲裁就绪前自动接管未启用。
- HTTPS 拒绝缺失和无效凭据。16 个并发公共读取由两端各处理 8 个，1 次回源、2 次合并、13 次命中。此为功能检查，不能用来估计稳定 QPS。
- Sentinel 在 9.8 秒后完成 Redis 切换。旧主只读回归。双缓存停机后返回已提交的数据，恢复后重新命中。RLS 和撤权后未返回不应共享的数据。
- 包内安装入口在不支持的 ARM64 主机上拒绝执行，未创建项目和 Manager 目录。失败回滚覆盖配置恢复、已运行服务保护、管理库和密钥保留。systemd 调用使用模拟，尚需真实 Linux 验证。
- 早期运行在角色包落盘时出现 A 的 K3s 退出，第二次捕获到退出码 1，未确认根因。通过的演练将制包前置并流式校验，未在同一虚拟磁盘再次落盘并导入 amd64 包。实机应重点检查磁盘压力下的 K3s 稳定性、SSH 落盘、原生镜像导入、服务重启和故障切换。
