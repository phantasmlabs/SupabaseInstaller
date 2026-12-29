# 已有项目的 Installer 离线升级

本流程只更新 Manager、内嵌界面和匹配的 Provisioner 或 K3s 管理脚本。各项目保留原 Supabase 版本、镜像、函数、数据库、存储租户、网络入口和接管策略。新版本不会自动接管网关、购买主机、安装 HPA 或放大 Realtime。升级验收期间不要同时执行运行时升级、恢复、轮换密钥、迁移或更改拓扑。

## 适用范围

| 来源 | 验收范围 | 到达版本 |
|---|---|---|
| 0c7a97f4、f44d0210 文件布局 | 本地 Compose，单管理员，已有项目均为本机独立部署，可含已正常停用的项目 | 原配置与密钥，Manager 064 → 068 |
| b2089626 | 项目专用 K3s Manager，绑定唯一项目，使用原服务凭据和原受限控制套接字 | 原集群和绑定，Manager 064 → 068 |

本表中的提交用于标明管理库或文件布局的参考基线。上线前另行读取目标机的实际提交、架构、迁移历史、配置修订和部署方式。此离线命令没有覆盖远程节点、多项目集群管理、原生 HA、可迁移卷、隔离恢复库或其他起点，原有安装和恢复入口保留。两台数据节点无独立见证时不允许自动升主。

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
| 标准双数据节点 K3s | 原 systemd 单元、凭据与控制套接字、项目及集群 UID、etcd 线性读、唯一写入口、两台数据节点、可选的独立见证和一条 TLS 同步流、租户与桶、函数部署 UID、当前配置与回退版本、外网 Auth 探测 | 无见证时要求自动升主关闭。已加入见证的 mixed 项目要求三个投票节点、原主库、有效的双控制器登记和已开启的接管保护。只切换项目 Manager、服务器管理服务、按需启动的 guard 模板和已绑定的项目 Worker。保留 guard.socket、K3s 和独立接管控制器。 |

任一身份标记缺失、存在历史轮换残留、配置与最后成功修订不一致、工作未结束、密钥不匹配或服务定义变化时停止。预检不会新登记数据库或自动修理冲突。旧项目先通过原有的受控身份核验和业务备份流程取得有效恢复点。不要根据当前扫描结果自行补写系统号、标记或绑定。

### 旧版 Compose 只读初检

运行 `audit-compose` 前，先完成包校验。单独准备 root 私有的初检 JSON，常规安装只需 `{"project":"supabase-manager"}`。初检不需要输入密钥。它检查两个服务的来源、实际进程与工作锁、管理库登记、服务健康、运行元数据和本机恢复点记录数。它不会发放批准值。缺少原有身份登记、服务状态冲突或修订不一致时停止。初检中 `registered` 只表示登记字段存在，`localPoints` 只统计管理库记录。真正的数据库证明和恢复演练由后续 `plan` 完成。

```sh
python3 -IB "$KIT/scripts/k3s/installer_upgrade.py" --manifest "$MANIFEST" \
  --profile /etc/sbi-upgrade/survey.json audit-compose
```

老版本使用外置环境文件时，工具要求两个服务的 `com.docker.compose.project.environment_file` 一致，文件须为 root 私有的绝对路径。只向 Compose 传递 `--env-file`，不将其作为 Shell 脚本执行。工具从两个服务相同的原镜像标签重现启动时的 `MANAGER_IMAGE_TAG`，然后逐一核对镜像 ID、原文件、配置摘要与实际挂载。不得通过编辑原文件、重打标签或覆盖摘要消除差异。

对于组可写的历史发行目录，只支持原来的单个 `docker-compose.yml`、外置环境文件和单独核准的发行副本。先从可信 Git 提交独立提取原版 Compose 文件并核对摘要，将副本放入专用、只有 root 可写、没有 .env 的目录。原件仅按固定文件名读取比对，不作为 Compose 输入。两份文件内容和原摘要都要匹配。初检 JSON 和正式清单的 compose 对象都应包含同一个 replay 字段。下方为文件布局示例。

```json
{
  "project": "supabase-manager",
  "replay": {
    "file": "/etc/sbi-upgrade/reviewed/docker-compose.yml",
    "sha256": "sha256-from-reviewed-release"
  }
}
```

在此模式下，新服务以及回退时重新创建的原版本服务均使用受保护目录作为 Compose 工作目录。保持原项目名、命名卷、绝对路径和外置配置。原部署文件与权限不变，保护副本和外置环境文件必须持续保留。

运行中项目要覆盖全部启用的服务。若管理库存有过时的健康状态，工具要求新的容器检查全部成功且晚于该状态，并核对实际数据库连接。认证模板辅助容器没有配置探针时检查其运行进程。历史字段不会被批量改写。停用项目要求登记和健康均为 STOPPED，原服务已退出，数据库正常关机，原数据挂载、配置卷与身份登记完整。工具仅以只读方式导出停用库，在无网络、无生产挂载的临时容器内启动副本，用密码、系统号、JWT 登记和旧版设置进行相同的只读复验。需预留容纳副本及恢复演练的 Docker 空间。没有原登记时不能从本次扫描创建登记，不能自动启动停用项目、跳过它或删掉其登记。

### 明确保留不接入新版管理的停用项目

默认仍全量核验。仅当所有者明确要求某些本地停用项目保持原状、不接入新版管理时，才可使用 `preserveStopped`。此模式不得用于集群、运行中项目、在途任务、轮换中的项目或有自动备份及 WAL 任务的安装。保留清单不会授予数据库身份，不得据此恢复服务。至少要有一个运行中项目通过完整的数据库和恢复点验证。

在初检 JSON 中加上 `"preserveStopped":["retired"]` 后执行 `audit-compose`。逐个核对停用项目的归属、状态、管理库修订和返回的 seal。保留来历明确的注册 ID。正式清单中的 compose 对象采用下列结构，原先的 replay 等字段仍需保留。

```json
{
  "project": "supabase-manager",
  "projects": {
    "shop": {"id": "reviewed-active-id", "system": "7400000000000000000"}
  },
  "preserveStopped": {
    "retired": {"id": "reviewed-stopped-id", "revision": 12, "seal": "reviewed-seal-from-survey"}
  }
}
```

两个清单必须互斥，合计覆盖全部登记。工具保留全库密文校验、配置和最后成功修订校验以及管理库归档。被保留项目的 Manager 状态和健康均须为 STOPPED，容器都已退出，数据库正常关闭。核对工作目录、私有卷、元数据、当前代次、函数与模板清单。旧项目原先没有模板缓存时锁定这一事实。不会补建缓存、启动数据库、读取对象内容或修改配置。只有本项目的只读 current 挂载可解析为对应代次。任何归属冲突或清单漂移均会停止。

被保留项目显示为 `databaseVerified=false`。候选 Manager 将保留清单绑定到管理库验证记录。项目仍可在列表中看到，详情、操作和配置 API 返回 423。Provisioner 拒绝访问对应工作区。移除或篡改保留策略会阻止候选 Manager 再次启动。需要重新接入时，先独立查明旧项目的修订和身份，准备可恢复的完整备份。当前版本不提供在线解除入口，若需返回原版管理范围，须在满足回退条件时走正式回退流程。原版不会执行新版的访问限制。

保留项目初检中的 `serviceDifferences` 展示两份服务记录的差异。仅允许保留明确核对过的历史 Storage 开关差异，两份记录都保持原样。其他服务差异直接停止。封存摘要同时绑定原始服务记录、完整配置和工作区。Docker 挂载按唯一目标排序后核对所有字段。管理库仍须通过原有的凭据认证、修订、部署和租约检查。保留项只返回封存信息，不能取得运行时证明。活动项目和常规停用项目仍须通过全部一致性校验。旧版本的封存摘要需要重新初检并核对。

### 旧版创建失败后遗留的回退状态

部分旧版在创建失败后启动清理，清理请求出错时没有写入结束事件。此时仅凭时间无法判断回退是否完成。Installer 只允许修复已脱离所有项目的特定创建失败记录，不会重试清理、删除运行时或把清理标为成功。

初检发现这类记录时返回脱敏证据及 `nextAction=history-plan` 后停止。正式 `plan` 也会先自动核查，若返回 `action=repair-history`，本次批准只适用于历史修复。两种入口均需使用原清单、原文件和同一台主机。初检清单不需要业务密钥，仅可用于初检和这一项历史维护。

```sh
installer_upgrade history-plan
# 核对全部记录的摘要、失败时刻、最后事件和处理结果
installer_upgrade repair-history --approve "$REVIEWED_HISTORY_APPROVAL"
installer_upgrade audit-compose
```

上述示例使用下方的 installer_upgrade 函数，PROFILE 指向初检清单。使用正式清单时改用 `plan`、`repair-history`、重新 `plan`。禁止直接把批准值从一个命令传给下一个命令。修复批准与升级批准互相隔离，均在十分钟后失效。

仅支持本机独立 Compose 的原始 064 管理库。每条记录均须来自 013 生效后、014 之前，结束于所有现存项目创建之前。要求原项目关联为空、020 回填的目标快照存在且字段全空、两个管理服务均在目标迁移后启动，并完整匹配从排队到创建失败和开始回退的九条事件。缺少目标行、仍有绑定、补偿记录、其他任务、租约、配置、备份或函数引用时整批停止。此流程不适用于集群、远程节点或当前项目的回退。

写入前工具在 /var/backups 下的专用私有目录生成 before.enc 和 receipt.json，独立随机恢复密钥保存在 /var/lib 下对应的 .key 文件中。保留并分开托管两者。隔离还原原始管理库、核对历史证据后，工具在同一个 SQLite 写事务内复核服务、数据库和工作锁。只把符合条件的创建操作记为 FAILED，写入收尾时间，逐条追加 LEGACY_ROLLBACK_CLOSED 事件。原始报错与全部历史事件保留，rollbackOutcome 为 unknown。成功后在同一目录写入 verified.json。若结果不明，先查回执与事件，不要重复执行写入或把隔离库覆盖到在线卷。

该备份用于核查修复前的管理记录，不能证明业务恢复能力。完成后照常核对全部项目的数据库身份、配置修订、实时健康及独立恢复点。修复不会颁发服务切换许可。

### 首次异机托管原主密钥

若没有独立保管的原主密钥，停在初检。不要把当前 .env 另存到同机后作为 masterFile，也不要生成新值替换原值。以下流程保留原密钥和已有密文。首次托管只建立从今天开始可独立取回的副本，无法追溯证明过去已有异机副本。若怀疑主机已失陷、证据来源不可信或无法核实历史凭据，停止，交给所有者核查。

1. **核对来源。** 核对服务、工作锁、原 Compose 配置和数据库身份。对于已执行过上述历史修复的 064 本机安装，另建一份只含 project、可选 replay 和 historyScope 的私有清单。historyScope 取自已经核准的 `sbi-history-<64 位摘要>` 目录末尾。使用该清单执行下列检查。不要为获取归档而发起历史修复。

   ```sh
   python3 -IB "$KIT/scripts/k3s/installer_upgrade.py" audit-escrow-source \
     --manifest "$MANIFEST" --profile /etc/sbi-upgrade/source-audit.json
   ```

   工具复查修复回执和密文，以独立的归档密钥在 /run 的私有 tmpfs 目录隔离恢复，逐条复核原事件及新增事件。它比较两份管理库中的管理员、配置、部署、凭据和版本，要求运行中项目存在四项基础凭据，使用当前 Manager 密钥认证解密两库的凭据。临时目录随检查结束清理。成功也只返回 `authorized=false`、`escrowed=false` 和核查结果。修复前归档和归档密钥都不能作为原主密钥或业务恢复点。

2. **确定保管人和接收端。** 由所有者批准目标设备、托管方式和加密导出范围。在服务器外生成专用接收密钥，私钥留在所有者控制的受保护密钥库。通过独立渠道核对接收公钥的完整 SHA-256。服务器只接收公钥。明确记录主机、部署、用途、托管时间、公钥指纹和密文摘要，禁止记录密钥明文、登录令牌或密钥所在文件的内容。不要与其他集群共用密钥。
3. **加密并取回。** 例如使用 RSA 3072 位、OAEP 和 MGF1 均选 SHA-256。服务器在内存中加密原主密钥及部署上下文，仅通过已认证的文件传输发送密文。保管端持久保存后重新打开密文，验证上下文，使用已核对指纹的服务器一次性公钥重新加密，仅返回密文。两端禁用调试输出和内存转储。严禁把明文放入终端、命令参数、剪贴板、聊天、日志、Git 或升级包。只有一台保管设备时应另行准备所有者控制的离线恢复介质，并单独验证。
4. **独立复验。** 服务器在 root 私有的 /run 目录以独占创建方式写入取回的 masterFile，权限 0600。核对取回值与原配置、在用进程完全一致。单独生成不同的 Manager 归档恢复密钥，另行保管。按原流程再次核对凭据、项目 ID、修订、数据库系统号、密码认证、JWT 绑定、函数清单与业务恢复点。任何冲突都停止。备份、认证规则变更、服务切换分别审批，托管不能授权这些操作。
5. **收尾。** 完成或中止后清除本次取回的临时明文和一次性私钥，保留原部署、受保护的异机密文、独立恢复材料和非敏感回执。后续复查或回退时从保管端重新取回到原清单路径。切勿删除原 .env、回退卷、已验证归档或唯一的恢复材料。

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

标准双节点使用下列 standard 字段替代 compose。identity 来自项目登记和已验证的备份记录，functionsUID 来自该项目已核验的 Functions Deployment。system 是数据库系统号字符串。完整预检要求填写 repository，指向含 database-identity 账本的原目录。工具会对照回执，不能通过替换仓库来绕过冲突。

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

服务路径取自现用 Manager 的私有环境和原始绑定。标准布局沿用 `/run/sbi-project-join/control.sock`。对于同机隔离的专用布局，项目名必须同时匹配 `sbi-<项目名>` 命名空间、`/opt/sbi-<项目名>-control` 下的 Manager、join.env 和信任文件、同名 systemd 覆盖、服务器管理服务、guard、控制组以及各自的状态目录。只接受原有的专用控制套接字 `/run/sbi-<项目名>-join/control.sock`。发送请求前验证对端进程和属主。专用布局仅支持原来没有额外配置 Worker 的部署。混用另一项目的路径、套接字、操作标识或集群登记时停止。不要重命名服务、覆盖默认登记或创建软链接。

需要先核实服务归属时，使用单独的初检清单和 `installer_upgrade audit-standard`。保留原主密钥的独立取回文件、独立恢复密钥、全套 standard 目标字段及未使用的 state 路径，仅在初检清单中设置 `"recovery":{}`。该检查核对 064 管理库、凭据投影、服务进程及套接字、项目账本、写入口、仲裁和同步副本。输出中的 `authorized`、`databaseVerified` 和 `recoveryVerified` 均为 false。初检不登记身份，不发放批准值。正式 plan 仍需核对数据库签名身份、Storage、函数、外部探测、已登记的恢复仓库及近期联合演练回执。核对 plan 列出的全部服务后再切换。

原来只有服务器管理套接字时，候选版提供限定到该项目的配置只读视图。只读视图不返回密钥、函数变量名或渠道凭据，也不会获得写权限。完成 schema 68 验收后，可按[双数据节点项目 Worker 接入与授权](project-worker.md)单独启用函数清单、受控发布、版本回退和指定 Worker 限制。接入期间常规升级和回退停止。未发生运行时变更时，可撤销并恢复原 Manager。已有合法运行时变更时，须保留 Worker 记录并为新版本建立独立恢复基线，禁止以原回执覆盖新版本。

已有独立配置 Worker 时须在 standard 里另列 `"worker":{"unit":"shop-worker.service","config":"/etc/sbi/shop/worker.json"}`。保留原身份、套接字、权限、私有配置和已有 workerBudget。若已具备函数和配置写权限且只有预算缺失，可在 worker 中增加以下三个字段。数值必须根据实际最短超时、并发和 Pod 资源审核，示例仅展示格式。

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

对照独立记录核准范围后填写 recovery。不能使用空文件、普通成功日志、单独的 Manager 备份或仅含数据库的归档作为业务恢复证据。首次切换要求业务恢复点在最近 24 小时内。后续回退不因原恢复点自然过期而失去资格，仍须检查原归档、密钥和所有绑定。

本机 Compose 为 projects 中的每个项目提供独立核准的本机恢复点，包括仍在管理范围内的停用项目。显式保留的项目只进入 preserveStopped，保留清单也计入 targetSHA256。下列是 recovery 的示例。使用实际备份 ID 和独立保留的原 manifest.json 摘要。仓库为 root 私有的 0700 目录。沿用原数据库备份的独立 32 字节十六进制密钥。若使用外部回执形式，原四个字段 receipt、sha256、verifiedAt、targetSHA256 必须指向私有 JSON，内容为下方两个字段加 `"version":1` 及同一个 verifiedAt。时间为 Unix 秒。

```json
{
  "targetSHA256": "verified-target-sha256",
  "points": {
    "shop": {
      "repository": "/srv/sbi-backup",
      "keyFile": "/etc/sbi-backup/database.key",
      "backupId": "verified-operation-id",
      "manifestSHA256": "original-manifest-file-sha256"
    }
  }
}
```

工具复核加密数据库及文件归档、签名清单、项目及修订、镜像和模板，并在隔离数据库执行恢复校验。恢复点要同时覆盖当前已登记身份、Storage 对象、函数文件、用户变量和运行配置。备份登记表为空时，可以使用有原始独立证明的仓库副本。没有可验证的完整恢复点时停止。历史备份仍可通过原有恢复入口校验，不能充当缺少当前身份登记的升级凭证。

#### 为当前本机项目生成 R2 镜像恢复点

对使用官方 Cloudflare R2 端点的本机项目，可先用单独的正式清单副本指定 `"recovery":{"captureR2":"shop"}`。保留原主密钥托管、项目登记、系统号以及所有其他目标字段。仅支持已有项目身份登记，Storage 使用项目 ID 作为租户，PostgreSQL 17 已允许本地 postgres 用户通过 peer 执行物理备份。初检发现缺少该规则时返回 `prepare-local-replication`，不会发放批准或修改认证设置。其他复制规则冲突时停止。

```sh
installer_upgrade point-plan
# 核对绑定、项目名、数据库大小、对象数量、容量以及目标主机
installer_upgrade capture-point --approve "$REVIEWED_POINT_APPROVAL"
```

批准仅能用于这一次采集。通过原 Storage 容器按登记的版本路径和 ETag 条件读取，不列举其他租户，不写云端。拒绝未结束的分段上传、非单段 MD5 ETag、未支持的对象属性、大小或摘要不符。采集前后检查对象清单。用加密缓存和两次项目文件检查生成独立归档，使用隔离启动的物理备份复验数据库身份与所有对象。若有并发变更导致不一致，本次结果不能用于切换。建议选择低写入时段。

仅保存核验通过的回执。原始清单和密文保存在 /var/backups/sbi-point-*，独立数据库恢复密钥在 /var/lib/sbi-point-*.key。将二者分别安全保管。把回执的 recovery 内容写入切换清单，若管理多个项目还需合并所有项目的 points。重新执行 plan 并核对独立的升级批准。不要把备份批准用于升级。隔离恢复时，对象副本在 `volumes/storage/<R2 桶>/<项目 ID>/<逻辑桶>/<对象名>/<版本>`。原始配置仍指向原桶，禁止直接启动恢复目录。工具不向原桶或新桶写入数据。常规 Manager 本地文件备份和 K3s 联合恢复路径保持不变。

#### 标准 K3s

使用 systemd `LoadCredential` 时，原始凭据仍须为 root 私有文件。部分主机会给只读凭据目录和文件显示 `0550` 和 `0440`。只有确认挂载为只读 tmpfs，且完整 ACL 仅允许 root 和实际 Manager UID 读取、所属组及其他用户均无权限时，Installer 才接受这种投射。初检会比对原始凭据和运行中进程看到的内容。联合备份还会核对宿主可见的投射，暂存和回退会核验同一服务收到的独立密钥。普通组可读、额外授权、挂载异常或内容不一致时停止，不要用 chmod 或重写凭据解决。

标准 K3s 使用现有联合恢复演练的原始报告及加密包。示例中的 receipt 应位于已登记仓库的 drills 目录，sha256 为原报告摘要，verifiedAt 取原报告 verifiedAt 的 Unix 秒。检查实际身份、联合封存记录、对象数、函数摘要、恢复目标达成结果和加密文件。不会在生产命名空间直接执行演练。

没有独立调度节点的双节点项目可以使用[独立 Docker 联合恢复演练](v3-docker-drill.md)。此时还须在下方 recovery 对象内加入 `dockerPeerSHA256`，使用独立核对的执行器证书 DER SHA-256。预检会重新验签。不要从待验报告提取指纹作为授权来源。

```json
{
  "receipt": "/srv/repository/drills/operation-id/report.json",
  "sha256": "original-drill-report-sha256",
  "verifiedAt": 0,
  "targetSHA256": "verified-target-sha256",
  "bundle": "/srv/joint/point-id.enc"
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

保留已核验的发行目录、原程序、覆盖、回执、密钥和新旧管理库。Compose 后续重建必须沿用已复验的工作目录、项目名、镜像标签、外置环境文件和文件顺序，并在末尾追加 `-f "$STATE/installer.compose.json"`，STATE 对应清单里的 state。systemd 的持久覆盖仅在这几个单元的 .d 目录下。不要用首次安装程序覆盖它们。验收期间只检查登录、只读配置、项目和业务，不做管理变更。

### 回退与中断恢复

同一次已批准的切换中，监督进程持有原锁。执行进程因明确的中断或被终止而退出时，监督进程仅在签名回执和服务状态吻合的边界自动处理。已停机且可以证明候选未开放时恢复原版。若已确认新 Manager 进入等待阶段（`held`），则重新核对同一启动实例、回退原件、密钥、恢复点和数据库身份后放行。已签收 `released` 或 `ready` 时只复验该实例，绝不重复放行或重启。放行标记与回执矛盾、结果未知、主机重启或监督进程也已退出时，按下文复核，不能把失败的身份检查当成中断重试。

专用 K3s 服务的状态查询会触发多个短连接。Installer 核对监听套接字、服务实例和本次查询的连接计数，最多等两秒让同一进程的最后一个查询实例退出。随后必须再次确认连接数为零且守卫空闲。额外连接、来源不明、实例失败或超时都会阻止切换。

若原回执停在 `stopping`，先逐条核对 systemd 日志，确认未实际停机且没有其他操作。仅对原 Manager 和专用服务器管理服务仍保持同一运行实例的项目，可以保留原套件、清单、回执及状态目录，在新清单中只更换 `state` 为独立的新路径，并增加以下顶层字段。

```json
{
  "previousAttempt": {
    "kit": "/opt/sbi-upgrades/previous",
    "manifest": "原套件 SHA256SUMS 的可信 SHA-256",
    "profile": "/etc/sbi/recovery/previous.json",
    "receiptSHA256": "已单独核对的原 receipt.json 的 SHA-256"
  }
}
```

重新执行 `plan`。工具验证原回执认证码、旧批准所绑定的进程和配置、数据库身份、完整恢复证据及启动边界。复核输出的 `previousReceiptSHA256` 和新计划，使用新批准执行 `apply`。停机前会再次核验。若服务已重启、出现暂存或放行文件，或任一证据不一致，保留现场并停止。不得删除原记录或沿用旧批准。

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

### 本机 Compose 升级演练

仅用于隔离验证。准备经核验、解包的同架构升级包，以及从 0c7a97f4 构建的本机 supabase-manager 和 supabase-provisioner 镜像，两者使用相同专用标签。需有该历史提交和离线 Go 缓存。使用合成管理库、独立网络和临时卷，无需宿主 Docker 套接字挂载或任何生产配置。

```sh
python3 -IB scripts/test-installer-docker.py "$KIT" --base "$HISTORICAL_TAG" --historical-base
```

该模式在 Compose 内验证 064 → 068 → 064 → 068 的服务健康、运行二进制、前端资源、登录、项目修订及各库完整性。默认模式使用宿主上临时编译的历史 Manager 验证回退登录。演练不提供线上升级批准值，不能免除目标机的身份、恢复点和业务检查。

### 带运行项目的本地验收

[2026-12-29 的隔离实测和回执](../audits/v3-control-keda-compose.md)使用历史程序通过原 API 创建项目。复验时在专用 Linux 测试机或隔离的临时 Docker 主机上操作，使用独立守护进程、全新密钥和空卷，避免把宿主 Docker 套接字、生产数据或已有管理库带入实验。

1. 用 0c7a97f4 的两个镜像和同提交的 `deploy/docker-compose.yml`、`deploy/docker-compose.backups.yml` 启动单管理员环境。启动前准备独立数据库备份目录和密钥。离线时缓存 self-hosted/v0.8.7、运行镜像、Auth 模板所需的 BusyBox 及对应版本的 Deno 依赖。官方 dind 环境应先完成 cgroup 初始化。
2. 参考该提交 `tests/integration/configuration_reconcile_test.go` 中的 `createCustomSMTPFunctionsProject` 和本地模板准备流程。通过管理 API 创建 standalone 项目，等操作成功且运行服务就绪。保存非敏感的容器指纹，验证真实 Auth 账号、受 RLS 约束的订单、私有对象原文和 Realtime 频道。运行历史 Provisioner 的 `prepare-backup --slug` 并提供实验项目名，再通过备份 API 提交 `{"scope":"local","coordinateStorage":true}`。协调期间可能长时间阻塞文件元数据写入，避免与切换窗口重叠。
3. 按上文执行 `audit-compose`、`scope` 和 `plan`，验证清单、项目修订、数据库身份和恢复点。复核批准范围后切换。每次切换期间从原入口定时读取基线订单，切换完成再核对容器指纹，用原凭据登录业务账号、追加订单、复读全部订单和原文件并加入频道。
4. 先通过 `verify` 和独立的 `rollback-plan`，再按手册核准回退。不要在回退前增加管理写入或删除审计记录。回退后验证新版产生的业务数据仍在。第二次升级使用新的状态目录，保留首轮回执，重做预检与批准。连续执行两次 `verify` 后核对管理员登录并再做一次协调备份，对前后两个备份分别做隔离恢复演练。只保留脱敏记录。
