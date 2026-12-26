# 已有项目的 Installer 离线升级

本流程只更新 Manager、内嵌界面和匹配的 Provisioner 或 K3s 管理脚本。各项目保留原 Supabase 版本、镜像、函数、数据库、存储租户、网络入口和接管策略。新版本不会自动接管网关、购买主机、安装 HPA 或放大 Realtime。升级验收期间不要同时执行运行时升级、恢复、轮换密钥、迁移或更改拓扑。

## 适用范围

| 来源 | 验收范围 | 到达版本 |
|---|---|---|
| 0c7a97f4 | 本地 Compose，单管理员，已有项目均为本机独立部署 | 原配置与密钥，Manager 064 → 068 |
| b2089626 | 项目专用 K3s Manager，绑定唯一项目，使用原服务凭据和原受限控制套接字 | 原集群和绑定，Manager 064 → 068 |

本表中的提交是本机回归使用的基线。上线前另行读取目标机的实际提交、架构、迁移历史、配置修订和部署方式。此离线命令没有覆盖远程节点、多项目集群管理、原生 HA、可迁移卷、隔离恢复库或其他起点，原有安装和恢复入口保留。两台数据节点无独立见证时不允许自动升主。

## 构建和校验

在可信的干净提交中使用锁定的前端依赖、Go 模块缓存、已核验的官方 SQL 与 Envoy 输入。可按仓库的 official-template.md 准备后两者。升级包不含用户 .env、生产配置、运行时镜像或凭据。

```sh
python3 -IB scripts/k3s/standard_airgap/upgrade.py --arch amd64 /absolute/private/output
# ARM Linux 使用 --arch arm64
```

解包后的 `docs/operations/cluster-rollout.md` 说明可选功能。独立目录 `metrics-adapter/` 只含同一提交编译的适配器和 Dockerfile。使用原集群计量入口时无需操作这个目录。请勿把含有真实地址或密钥的网关候选文件放进构建目录。

通过独立可信渠道核对完整提交、平台及外部 SHA256。先验证压缩包，再解到全新目录并在其中执行 `sha256sum -c SHA256SUMS`，核对 release.json。包内清单只用于检查传输完整性。保持旧版本和新版本目录分离，不对现有安装目录做覆盖解压或镜像同步删除。

## 自动切换现有安装

在目标 Linux 主机本地使用已验证的同一份离线包。要求 Python 3.10 及以上、root、可读取本机 /proc、支持原子交换的本地文件系统。解包到全新的 /opt/sbi-upgrades/版本号，目录与脚本须允许原服务用户遍历和读取，程序须可执行。仅 root 可写。不要从 /tmp、用户家目录或软链接执行。先从独立可信渠道核对 tar 包和 SHA256SUMS 文件本身的 SHA256。包内脚本的自检不能替代这一步。

| 目标 | 自动核对 | 切换边界 |
|---|---|---|
| 本机 Compose | 原项目名和完整文件组合、实际配置哈希、镜像 ID、容器和本机管理卷、在用的数据库与工作锁、全部本地项目的代次与修订、已登记的 PostgreSQL 身份、当前函数与模板摘要 | 复用原镜像，只读挂载两个程序，只重建 provisioner 和 manager。使用原端口和备份卷。 |
| 标准双数据节点 K3s | 原 systemd 单元、凭据与控制套接字、项目及集群 UID、etcd 线性读、唯一写入口、两台登记节点和一条 TLS 同步流、租户与桶、函数部署 UID、当前配置与回退版本、外网 Auth 探测 | 保留无见证、自动升主关闭的状态。只切换项目 Manager、服务器管理服务、按需启动的 guard 模板和已绑定的项目 Worker。保留 guard.socket、K3s 和独立接管控制器。 |

任一身份标记缺失、存在历史轮换残留、配置与最后成功修订不一致、工作未结束、密钥不匹配或服务定义变化时停止。预检不会新登记数据库或自动修理冲突。旧项目先通过原有的受控身份核验和业务备份流程取得有效恢复点。不要根据当前扫描结果自行补写系统号、标记或绑定。

### 准备目标清单

每台主机各自准备一个 root 私有的 0600 JSON 文件。state 的父目录必须存在，state 本身必须尚未创建。两个密钥文件分别保存独立托管的原主密钥和不同的随机恢复密钥，均使用标准 Base64 表示 32 字节。不得放入命令参数、工作树或离线包。使用完整且已经核验过的业务恢复点回执。所有文件和祖先目录均不可供非 root 用户写入。示例标识均为占位符。

```json
{
  "state": "/var/lib/sbi-upgrade-shop-01",
  "masterFile": "/etc/sbi-upgrade/escrowed-master",
  "recoveryKeyFile": "/etc/sbi-upgrade/archive-key",
  "recovery": {},
  "compose": {
    "project": "supabase-manager",
    "projects": {
      "shop": {"id": "project-id-from-records", "system": "7400000000000000000"}
    }
  }
}
```

列出管理库里的全部本机项目。仅支持原有 manager-data 本地命名卷、固定容器路径、本机 Docker 套接字和两个 Installer 服务。原 Compose 配置须能在原工作目录用现有文件完全复现，镜像标签须指向仍在运行的相同镜像。保留原 .env 和覆盖文件。预检拒绝隐式换镜像或修改权限。

标准双节点使用下列 standard 字段替代 compose。identity 来自项目登记和已验证的备份记录，functionsUID 来自该项目已核验的 Functions Deployment。system 是数据库系统号字符串。配置有本机恢复仓库的项目还应填写 repository，指向含 database-identity 账本的原目录。工具会对照回执，不能通过替换仓库来绕过冲突。

```json
{
  "standard": {
    "identity": {
      "cluster": "kube-system-uid", "namespace": "shop", "namespaceUID": "namespace-uid",
      "name": "shop", "operation": "0123456789abcdef0123456789abcdef", "keysUID": "pg-keys-uid"
    },
    "functionsUID": "functions-deployment-uid", "system": "7400000000000000000",
    "api": "https://api.example.com", "tenant": "shop-tenant", "bucket": "objects"
  }
}
```

原来只有服务器管理套接字时，候选版提供限定到该项目的配置只读视图。只读视图不返回密钥、函数变量名或渠道凭据，也不会获得写权限。已有独立配置 Worker 时须在 standard 里另列 `"worker":{"unit":"shop-worker.service","config":"/etc/sbi/shop/worker.json"}`。保留原身份、套接字、权限、私有配置和已有 workerBudget。若已具备函数和配置写权限且只有预算缺失，可在 worker 中增加以下三个字段。数值必须根据实际最短超时、并发和 Pod 资源审核，示例仅展示格式。

```json
{
  "budget": {"parallelism": 1, "totalMs": 410000, "idleMs": 160000},
  "gatewayFile": "/etc/sbi-upgrade/verified-gateway-policy",
  "gatewaySHA256": "sha256-of-reviewed-gateway-file"
}
```

工具比对文件摘要和资源约束，不推断公网链路的超时。预算通过绑定原配置摘要的服务覆盖生效。不会改动现有 Deployment、ConfigMap、函数参数或源码。原配置发生变化后必须重新评估，不能覆盖旧预算或放宽权限。新限制只在管理员另行保存时才作用于函数。Worker 使用 backupSocket 时必须同时指定已登记的 repository。

### 预览、批准与复验

```sh
KIT=/opt/sbi-upgrades/已核对的提交
PROFILE=/etc/sbi-upgrade/target.json
MANIFEST=从可信渠道获得的SHA256SUMS文件摘要
installer_upgrade() {
  python3 -IB "$KIT/scripts/k3s/installer_upgrade.py" --profile "$PROFILE" --manifest "$MANIFEST" "$@"
}
installer_upgrade scope
```

对照独立备份记录确认目标。将 recovery 的空对象替换为下面的内容，verifiedAt 使用实际完成独立验证时的 Unix 秒数，targetSHA256 使用上一步返回且已核对的范围摘要。首次升级要求验证时间在最近 24 小时内。这里检查的是回执文件、验证时间和目标范围。工具不会替操作员认定业务备份完整，也不会触发业务数据库恢复。

```json
{
  "receipt": "/etc/sbi-upgrade/verified-recovery-receipt",
  "sha256": "sha256-of-the-verified-receipt",
  "verifiedAt": 0,
  "targetSHA256": "verified-target-sha256"
}
```

```sh
installer_upgrade plan
# 审阅目标、版本、服务清单与身份摘要后，单独执行
installer_upgrade apply --approve "$REVIEWED_APPROVAL"
installer_upgrade status
installer_upgrade verify
```

plan 不停服务。批准值有效期 10 分钟，绑定清单、主机、程序、运行实例、配置和项目身份。不要从 plan 自动管道到 apply。apply 会重新预检并用两个临时文件验证原子交换支持。请在维护窗口冻结管理修改。业务流量无需切换。

管理进程退出后，工具检查工作锁和 WAL，单独加密备份管理库，在临时目录隔离恢复核验。随后用原服务身份暂存并核对副本。原子交换保留 manager.db 的原路径、挂载与完整旧库。候选 Manager 在首启核验期间不开放 API、调度器或管理写入。只有服务、实际工作锁、凭据、项目修订、数据库与函数清单复验通过后才发布本机放行文件。随后核验就绪与项目身份。status 中的 ready 表示本次切换完成，verify 会重新读取现场。

保留已核验的发行目录、原程序、覆盖、回执、密钥和新旧管理库。Compose 后续重建必须沿用原项目名、原文件顺序，并在末尾追加 `-f "$STATE/installer.compose.json"`，STATE 对应清单里的 state。systemd 的持久覆盖仅在这几个单元的 .d 目录下。不要用首次安装程序覆盖它们。验收期间只检查登录、只读配置、项目和业务，不做管理变更。

### 回退与中断恢复

```sh
installer_upgrade rollback-plan
installer_upgrade rollback --approve "$REVIEWED_ROLLBACK_APPROVAL"
installer_upgrade verify
```

已进入维护或已上线时，先在私有副本上完整评估能否回退。正式回退会重新取锁、备份 068、比对全部持久内容，再生成独立的 064 回退库，恢复原服务并复验。允许的额外差异仅限可完整带回的未通知监控样本和固定类型告警。用户、角色、MFA、通知投递、用户审计、业务操作或配置改变时保留双方并停止。不会降级 Supabase 或覆盖业务数据。

如果切换在首次启动前中断，先执行 status。仅在 stopped、backed-up、prepared、switched 阶段，并能确认 Manager 已退出、没有启动或放行记录、原件和已交换的候选文件与记录逐字相符时，才可使用 `recover-plan` 和 `recover --approve "$REVIEWED_RECOVERY_APPROVAL"` 返回原服务。其他不明状态、部分服务丢失、未合并 WAL 或回执不一致均须保留现场后核对。不要删除工作锁、WAL、回执或放行文件，也不要反复执行写命令。

## 手工维护参考

以下是底层命令和原有离线流程的说明。自动流程已接管对应步骤。不要混用两套切换步骤，也不要用手工路径跳过冲突。

### 停机前的只读核对

1. 记录 Manager、Provisioner 或 Worker 的实际版本、镜像摘要、启动参数、服务名、主机架构、UID/GID、附加组、挂载、密钥来源、监听和代理地址。记录项目 ID、配置和最后成功修订、服务就绪数、函数文件清单和摘要、数据库系统号及身份校验结果。只记录比对结果和不可逆摘要，不打印令牌、密钥或完整环境。
2. K3s 还需核对集群和命名空间 UID、操作标识、项目名、数据库写入口、已登记的 TLS 同步流、控制器和见证、入口探测、Storage 桶及租户前缀。K2 必须是同一个主库、一个已登记的同步副本、无自动接管。见证型部署还要有独立见证、仲裁和新鲜控制器证据。不要通过重登记或改配置来让预检通过。
3. 保留近期可验证的完整业务恢复点和独立托管的原主密钥。使用单独的随机 32 字节恢复密钥，按原有流程创建加密控制面备份并隔离验证。核对工作卷和离线暂存目录可用空间。至少能同时存放原件、迁移副本、回退副本及 SQLite 临时文件。
4. 冻结管理修改，等所有作业、回退和配置租约结束。停下对应 Manager 的自动重启和管理写进程，保留应用流量、数据库、网关和独立接管服务。在进程退出后备份整个原管理卷、属主、权限、环境文件、绑定、外部凭据、各服务覆盖和对应版本。保护 SQLite 的 WAL 和 SHM，不能只复制正在使用的 manager.db。

### 准备 068 副本

用候选 Manager 二进制和原 Manager 的受保护环境、身份、用户及挂载运行一次性命令。输入文件必须来自独立安全保管的原 MASTER_ENCRYPTION_KEY，内容为 32 字节密钥的标准 Base64。不要把密钥放进命令参数、历史或日志。原环境里的主密钥同时保留，二者必须一致。

```sh
# CURRENT_DB 是原服务的实际绝对路径。NEXT_DIR 不能预先存在。
MANAGER_DATABASE_PATH="$CURRENT_DB" "$KIT/bin/manager" stage-upgrade "$NEXT_DIR" < "$ESCROWED_KEY"
```

命令取得原工作锁，通过 SQLite 一致性快照读取已提交的 WAL，在独立私有目录迁移和核验。只在通过后发布 NEXT_DIR/manager.db。支持当前和历史密文、项目绑定、不可混用的部署模式、MFA 和密钥校验。密钥校验记录随 SQLite 备份迁移。管理会话在新副本失效，Supabase 用户会话保留。原件保持离线可用。任何非零退出、绑定异常、修订漂移、工作锁冲突或不完整迁移都必须停在原版本，不要复制半成品或强制跳过预检。

### 本地 Compose

沿用原 Compose 项目名、环境、文件组合、备份和代理覆盖。可从已核验的原 Manager 和 Provisioner 镜像分别制作独立新标签，只替换相应的 /usr/local/bin/manager 或 /usr/local/bin/provisioner。保留原非 root Manager、权限、Docker CLI、证书、卷、网络和健康检查。也可按该提交在隔离环境重建镜像。不要直接使用其他部署的默认 compose 文件。

使用原管理卷的完整离线副本，候选 Manager 以原 UID 在卷内创建全新的暂存子目录。一次性任务禁止启动依赖和公开端口。切换时保留所有非数据库文件，卷映射和数据库路径需与实际启动及备份作业一致。只重建指定的 Manager 和 Provisioner，禁止对 Supabase 项目执行 down、删卷、重新安装或重新应用配置。切换后用原服务的就绪检查验证 Provisioner 和 Manager。

### K3s 项目专用 Manager

保留原目录、原管理地址、凭据投影路径、专用套接字权限、SSH 转发、项目状态账本、服务环境和安装脚本的参数。仅将本次更新涉及的管理程序切换到同一发行目录，保持接管进程、K3s、数据库和业务工作负载运行。不要用首次安装命令重新生成绑定或密钥，不重载不相关的 systemd 单元。

若使用 systemd DynamicUser 与 LoadCredential，请在原服务已停止后，通过同名服务的受控临时覆盖执行一次性暂存。保留原 StateDirectory、组、EnvironmentFile、沙箱和 LoadCredential，使原 binding 中的 tokenFile 在同一路径可读。临时设置 Type=oneshot、Restart=no，清空旧 ExecStart 后仅执行候选二进制的 stage-upgrade，StandardInput=file 指向独立托管的受保护输入。核实退出码后移除本次临时覆盖，保留原有覆盖。禁止在服务外伪造 /run/credentials 或修改 binding 适配临时路径。核对新 Worker 的 Python 模块、原套接字协议及权限后再切换。

### 验收与退出

- 对新副本明确设置 `SBI_EXPECT_EXISTING_MANAGER=1`。首次启动会拒绝空目录、未迁移库、错误主密钥或项目绑定冲突。保持原卷离线。先在限制管理流量的状态下核验 /health/ready、静态页面和登录。不要在试运行阶段保存设置、变更用户或产生业务管理写入。
- 在开放管理操作前再次核对项目身份、修订、数据库身份、TLS 同步、函数清单、应用入口、业务只读探测及存储租户。底层严格回退命令会拒绝新增告警或审计记录。自动流程只允许上文列出的可完整保留的监控差异。保留新旧数据库及对应版本直至验收结束。
- 若尚未使用新副本，原服务可用原卷及原版本恢复。新副本已经启动时先停止管理写入，用候选二进制校验并生成独立回退库。

```sh
MANAGER_DATABASE_PATH="$NEXT_DIR/manager.db" "$KIT/bin/manager" stage-rollback "$CURRENT_DB" "$BACK_DIR" < "$ESCROWED_KEY"
```

只有原 064 重新迁移后的所有持久内容与当前 068 相符时才能发布 BACK_DIR/manager.db。忽略的差异限于临时管理会话和新增迁移的时间戳。角色、密码、MFA、审计、告警、配置、凭据、操作记录或其他持久内容改变都会拒绝直接回退。此时保留两边完整状态并停止，按差异制定兼容修复，禁止覆盖新库、删除审计记录或改低版本号。旧程序仅连接已通过校验的 064 回退副本，恢复对应的程序和服务配置，再次核验登录、业务及备份路径。不要对正在服务的业务库做历史时间点覆盖。

## 可选加固

新的 Compose 示例和 K3s 安装默认启用 `SBI_REQUIRE_ADMIN_MFA=1`，未绑定的管理员只能进入验证器登记流程。已有环境沿用原策略。升级确认后可在独立管理入口启用该项，先确认恢复材料可用。集群还可在已有签名通知配置完整后启用 `SBI_ALERT_HEARTBEAT=1`，默认关闭。详见 cluster-observability.md。
