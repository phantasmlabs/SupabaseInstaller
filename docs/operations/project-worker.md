# 双数据节点项目 Worker 接入与授权

适用于已通过 [Installer 升级](installer-upgrade.md) 验收、具有 schema 68 签名回执、已登记数据库身份及联合恢复点的双数据节点项目。支持标准服务布局和 BGS 使用的项目独立服务布局。已有通用 Worker、无验收回执、正在演进或已经换主的项目停止办理。常规升级不会自动授予新权限。

接入由主机管理员单独批准。Installer 自动生成项目专属的 systemd 套接字、按需服务、受保护的授权记录及 Manager 启动覆盖。首次接入和恢复原版会短暂停止并重新启动该项目的 Manager，选择管理操作空闲的时间执行。不会重启服务器管理服务、接管控制器、K3s 或 Supabase 工作负载。授权和撤销无需重启，也不修改项目配置、函数源、数据库或对象存储。

## 预检和安装

有项目 Worker 的新版 Manager 使用现有只读发布回执协调升级。管理请求在请求期间持有共享锁，升级先等待在途请求退出，最长 30 秒。获取独占锁后才检查 Worker、项目和服务。维护期间新的项目请求返回 409 和 `INSTALLER_MAINTENANCE`。配置页只自动重读，变更不会重放。告警保留原状态，投递与心跳独立运行。旧 Manager 尚未支持该锁，首次升级仍需选择后台空闲窗口。旧版守卫的失败状态不自动清除。

本次批准的切换由本机父进程保留租约。子进程意外中断时，父进程核对本次签名停机回执、启动实例、目录库、授权、恢复点和原始文件。确认停机且文件完整时回到原版本，确认新实例已签名且复验成功时完成交接，不再次启动。未签名、部分交换、文件替换、账本或权限变化均停止，保留证据。整机掉电或父进程退出仍要按下文检查续办条件。

在 Manager 所在的 Linux 主机以 root 执行。使用 Python 3.10 以上版本。按升级手册独立校验原包和新包，将新包解到单独的、仅 root 可写且允许服务用户遍历的 /opt 子目录。新包的 release.json 应有 `inventoryProtocol=2`。使用 Realtime 重建恢复还须有 `controlledServices=1` 和 `realtimeRecovery=1`。保留原包、原升级目录及其 profile，勿重写原回执或调整控制套接字。已安装协议 1 的项目先用原来的协议 1 工具撤销授权、恢复并复验原 Manager，再单独接入协议 2。禁止复用旧授权或覆盖原目录。

协议 2 分离本机清单和变更套接字，分别使用 `/run/sbi-inventory-<OP>.sock` 和 `/run/sbi-changes-<OP>.sock`。两者均校验 Manager 的进程、可执行文件、服务定义、项目绑定和凭据投影。变更还须匹配接入时的 Manager 服务实例。请求由独立低权限进程解析。固定执行程序只接收限定字段，按登记范围自行构造变更。Manager 无需 kubeconfig 或集群管理权限。不要将这些套接字转发到网络。

- `KIT` 和 `INSTALLED_KIT` 分别是新包和已验收原包的绝对路径。`MANIFEST` 和 `INSTALLED_MANIFEST` 分别是经独立核对的两个 SHA256SUMS 文件本身的 SHA256。
- `PROFILE` 为原升级使用的受保护 profile。安装、完整复验和恢复原版时，须在原受保护路径提供独立托管的原主密钥和恢复密钥。按原托管流程临时取回并在完成后收回。密钥内容不得出现在命令、环境变量或工单中。
- `OP` 取自该 profile 的 `standard.identity.operation`，为 32 位小写十六进制标识，不含 `ha.k3s-` 前缀。不要使用显示名、节点名或同机其他项目的标识。

在已设置以上变量的 shell 中定义两个调用入口。

```sh
project_worker_access() {
  python3 -IB "$KIT/scripts/k3s/installer_worker.py" \
    --operation "$OP" --manifest "$MANIFEST" "$@"
}
project_worker_release() {
  project_worker_access --installed-kit "$INSTALLED_KIT" \
    --installed-manifest "$INSTALLED_MANIFEST" --profile "$PROFILE" "$@"
}
```

先运行 `project_worker_release install`。核对返回的项目、动作、范围摘要、权限和到期时间。主机接入和授权均需两次调用，第一次仅输出计划，第二次必须使用同一动作本次计划的 `approval`，有效期 10 分钟。计划只用于确认本次操作，授权持续到显式降级或撤销。不得自动把计划输出传给执行命令。

```sh
project_worker_release install --approve "$INSTALL_APPROVAL"
project_worker_release verify
```

Installer 核对原进程、受管服务、主机和集群绑定、联合恢复证据、数据库写入口、登记的投票节点、一条 TLS 同步流和对应的接管状态。核验 Functions 的 Deployment UID、默认参数、JWT 校验、不可变 ConfigMap、挂载及历史指针。切换前后复验身份，初次启动还须通过真实零权限握手。只有全部成功才允许单独授权。第一次成功应显示 `install`、修订 1 和空权限。

## 升级已授权的协议 2 Worker

已接入 Realtime 恢复定时器且持有有效 `grant` 的项目，使用标有 `workerRelease=1` 的新包。保留原安装包和 profile。另行核对当前运行包、清单和主机已登记的 scope.json 摘要。使用新工具为当前修订制作联合恢复点并完成隔离 Docker 演练。将独立核验的 recovery 对象单独存入 root 专属文件，含 receipt、sha256、verifiedAt、targetSHA256、bundle 和 dockerPeerSHA256。旧演练仍可验证原安装回执，缺少已签名的完整资产摘要时不能用于本次切换。

```sh
project_worker_upgrade() {
  project_worker_release upgrade --current-kit "$CURRENT_KIT" \
    --current-manifest "$CURRENT_MANIFEST" --current-scope "$CURRENT_SCOPE" \
    --recovery-profile "$RECOVERY" --recovery-sha256 "$RECOVERY_SHA" "$@"
}
project_worker_upgrade
# 复核新旧范围、配置修订、授权、预算、同步流和恢复证据后，在十分钟内执行
project_worker_upgrade --approve "$UPGRADE_APPROVAL"
project_worker_release verify
```

### 历史独立项目的节点信任登记

仅用于原来 `binding.json` 的 `hosts` 为空、没有 `autoCIDRs`、独立 Starter 目录为空的项目。先在无见证状态下按上节升级到包含 `register-pair` 的版本并完成 `verify`。以下命令使用刚刚验收的运行包。不能用新程序代替旧包执行登记，不能改写原绑定、原授权或原数据库账本。

1. 独立核对现有 mixed 备用节点和计划加入的 witness 的私网 IP、SSH 端口及 Ed25519 主机指纹。核对当前 Worker scope、两端已审核的软件包和主机上的控制器版本。不要以本次扫描结果作为授权依据。
2. 为本项目单独准备 root 所有、权限 0600 的 JSON 文件。下面的地址仅作示例。若已在备用机登记待命服务，`pendingUID` 必须来自原登记证据，且与备用机绑定及集群中的待激活 Secret 完全一致。仅当两边都没有登记时才可使用 null。
3. `primarySHA256` 取经审核的主机 `sbi-starter-ha@.service`、`v3.py`、`starter_controller.py`、`starter_evolve.py` 四个文件的 SHA-256 小写十六进制串，按此顺序组成无空格、无换行的 JSON 数组后再计算 SHA-256。`peerSHA256` 在经审核的备用机代码目录中用 `sha256sum v3.py starter_controller.py starter_evolve.py sbi-starter-peer@.service | sha256sum` 得到。两端控制器必须支持配对协议。
4. 将文件及其独立核对的摘要分别提供给 `PAIR_PROFILE` 和 `PAIR_SHA`。通过标准输入提供 mixed 节点的 SSH 私钥，使用受保护的临时来源。不要把私钥放进 JSON、命令行参数或环境变量。

```json
{
  "scope": "<当前 Worker scope SHA256>",
  "pendingUID": null,
  "primarySHA256": "<主控制器摘要>",
  "peerSHA256": "<备用控制器摘要>",
  "hosts": [
    {"role":"mixed","host":"10.0.0.2","port":22,"user":"root","fingerprint":"SHA256:<备用节点指纹>"},
    {"role":"witness","host":"10.0.0.3","port":22,"user":"root","fingerprint":"SHA256:<见证节点指纹>"}
  ]
}
```

```sh
register_pair() {
  project_worker_release register-pair --pair-profile "$PAIR_PROFILE" --pair-sha256 "$PAIR_SHA" "$@" < "$MIXED_KEY_FILE"
}
register_pair
# 人工核对项目、scope、两台主机、createPeer 和 pendingUID。计划有效期十分钟。
register_pair --approve "$PAIR_APPROVAL"
project_worker_release verify
```

预览仅检查，不签发节点令牌。批准且 `createPeer=true` 才会创建待激活 Secret、在备用机写入项目绑定并启用待命服务。共享模板仅可按原字节复用，不替换其他项目的服务。若中途失败，保留现场并独立核对 UID、服务和绑定，不能按名称重新认领。成功后独立 Starter 目录内的 `pair-trust.json` 由 Worker 原签名密钥认证。登记不会接入见证、开启接管、调整调度、改变授权或开放端口。

#### 历史 Fleet 控制器

仅在确认共享模板来自历史 Fleet、缺少配对模块且本项目实例尚未启用时，在上述登记文件中额外提供 `fleetSHA256`。禁止用当前扫描结果自行批准。按以下规则从独立审核的历史包和目标包生成三个摘要，JSON 均按键排序并使用紧凑编码。

- `fleetSHA256` 对历史实例化前的共享模板、历史 v3.py、缺失模块的 JSON null、历史 starter_evolve.py 四项摘要组成的数组取 SHA-256。仅支持匹配的 Fleet 工作目录和完整模板。
- `primarySHA256` 按标准顺序计算，使用目标包的主控模板，将标准脚本目录替换成已登记升级包的 scripts/k3s，并使用项目专属 /opt/sbi-项目名-control/join.env。其余三个模块均来自该包。
- `peerSHA256` 对 `installer_fleet.payload(args,scope)` 的编码取 SHA-256。内容包括项目操作号限定的目录、专用服务定义及目标包中所有已登记的顶层 Python 模块。不得上传工作树、用户数据或 SSH 私钥文件。

先预览并核对返回的 fleet 摘要，再用同一资料审批。仅写入项目级 systemd 实例和独立备用代码目录。主控保持 disabled、inactive，备用仅等待指定 UID 的 pending 记录。保留共享模板、原目录和已签名 Worker 授权。中断后如有部分文件、未知实例或冲突，停止并保留现场。仅当两端实例及待命记录都已完整核实才能带原 pendingUID 重新预览。不得删除或覆盖冲突文件。

后续加入仍需单独授权。见证接入前要重新确认备用服务在线，并在后台对同一见证执行预览和确认。变更 Worker 授权、配置修订、服务实例或控制器登记会使原审批失效。守卫复验双节点仲裁、同步流和数据库身份，再核对新节点的 UID、隔离和租约。见证和配对绑定在同一次项目账本写入中生效。完成后按下节用独立的目标包办理 Worker 交接。

### 已授权项目首次加入见证后的交接

仅适用于已登记独立控制服务、原主库未切换的 mixed 双数据节点项目。先独立核对见证节点的 Kubernetes UID。等加入流程完成、三个投票节点 Ready、见证隔离和租约正常、控制器已持有有效任期且自动接管就绪后，为当前修订完成联合恢复演练。此时用下列命令替代上面的普通交接。旧 Worker 在拓扑变化后会拒绝写入。

```sh
project_worker_upgrade --witness-uid "$WITNESS_UID"
# 核对返回的 witness 名称、私网地址和 UID，并确认 automatic 为 true
project_worker_upgrade --witness-uid "$WITNESS_UID" --approve "$UPGRADE_APPROVAL"
project_worker_release verify
```

若保留当前运行包，在上述两次升级命令中均添加 `--topology-only`。可使用独立核验的新版维护包执行命令，此时 `--manifest` 指向维护包摘要，`--current-kit` 和 `--current-manifest` 必须指向已签名的运行包。预览应显示 `topologyOnly=true`、原 `manifest`、维护包 `verifier`、正确的见证 UID 和新的 scope。使用原运行包执行最终 `verify`。运行包自身已支持该流程且两个包路径相同时，也必须提供见证 UID。

同版本交接只接受有独立签名配对记录和控制服务启动回执的项目。交接会短暂停止并重新启动管理后台及项目服务器管理服务。只更换只读、写入和 Realtime 恢复三个服务的启动校验摘要，保留原程序、套接字、定时器和授权链。恢复点复验、见证租约、控制器任期、原写主和同步流检查均须通过。中断时保留相同的维护包、参数及 `--topology-only`，通过 `resume-upgrade` 重新审阅。恢复旧服务不会撤销见证加入，交接完成前旧范围仍拒绝写入。

同次中断续办须传入相同的 `--witness-uid`。成功后常规升级省略该参数。原回执和授权历史保留，新签名范围绑定见证、控制器实例和任期。控制器正常续约及 WAL 前进不会改变授权。换主、重新选举、控制器重启、节点替换或其他配置变化均须停止并单独复核。切回旧程序不会删除见证或恢复旧范围的写权限。

独立控制服务布局还要求新版包标有 `projectControl=1`。预检会从原安装回执重建旧服务定义，并分别检查原包、当前包和目标包。核对输出的 `projectControl` 协议、发布摘要和能力列表。确认后短暂停止该项目的 Manager 和服务器管理服务，将两者、按需启动的节点守卫模板和 Worker 执行程序切到同一包。守卫监听套接字一直保留。控制服务启动后须先通过对端身份、状态和只读配置检查，再启动 Manager。常规共享服务布局沿用原有切换范围。

Manager 只在控制服务和守卫报告相同的发布摘要、协议和能力时开放项目生命周期、运行时、Realtime 和 Envoy 操作。Actions 菜单显示协商结果。每次预览与执行都重新校验，拓扑、数据库身份、同步副本、见证和接管保护仍独立生效。升级 Installer 不会升级 Supabase 运行时。

授权事件、变更签名、定时器、网关预算、业务配置和工作负载保持原样。旧审批随范围变更失效。项目 Worker 目录中的 `release-<新范围摘要>/handoff.json` 保留原范围和签名链。独立布局的 `control-stopped.json` 和 `control-started.json` 分别关联 Manager 停机和启动回执。回退到旧格式时，独立的 `control-rollback-<激活摘要>.json` 保留签名依据，原版仍能校验激活记录。遇到不一致立即停止，保留原包和所有回执供排查。禁止删除记录、强制重试或用首次接入的 restore 覆盖后续修订。

### 处理升级中断

升级持有项目 Worker 独占锁，定时器始终启用。自动检查遇到该锁会记录 deferred，下一轮重新读取授权、进程和租户。升级程序最多等待同一个正在启动的 Realtime 任务 4 秒。只兼容本次持锁以后启动的旧版任务因抢锁失败退出 1。其他异常退出、监听连接、授权或身份冲突均停止。

停机后、交换前收到挂断或终止信号，复验通过后会重新启动原版。若已开始交换，程序先完成受保护的切换或回退。新版启动请求失败且确认从未启动，或已核实的 Manager 未通过就绪探测时，程序复核原包、签名、数据库身份、同步状态、网关、业务资产与权限，按原字节恢复服务定义并重新核实原版进程。回退成功仍报告升级失败，保留 `rollback.json`。用原运行包执行 `verify`，重新升级须重新预检。控制服务实例不符、停机期间有新守卫连接、能力冲突、服务定义部分替换或缺少必要签名时停止，禁止接纳未知进程。

进程被强制终止后，先用目标包检查 `resume-upgrade`。保持原安装包、运行包、目标包、原 scope 和联合恢复点不变。仅支持同次开机中有签名交接记录、服务文件完整属于同一版本且尚未发布新范围的状态。原进程仍在时须匹配原实例。已停机时复查停机时间、目录数据库、独占租约和两个版本的读取结果。新进程已经启动时须匹配已签名的启动实例。复核 `handoff`、`managerRunning`、`unitsSwitched`、授权、目标范围及恢复证明后，单独批准 10 分钟内的新计划。

```sh
project_worker_resume() {
  project_worker_release resume-upgrade --current-kit "$CURRENT_KIT" \
    --current-manifest "$CURRENT_MANIFEST" --current-scope "$CURRENT_SCOPE" \
    --recovery-profile "$RECOVERY" --recovery-sha256 "$RECOVERY_SHA" "$@"
}
project_worker_resume
# 人工复核后使用本次续办凭证，不能复用原升级凭证
project_worker_resume --approve "$RESUME_APPROVAL"
project_worker_release verify
```

对于 `Type=simple`，systemd 在子进程执行 Manager 文件前就可能返回成功。切换会等同一实例、同一 PID 的 systemd 启动进程完成执行，再核对二进制和凭据。遇到其他程序或身份冲突立即停止。

若新 Manager 已启动，签名的 `handoff.json` 和 `stopped.json` 完整，但还未写入 `started.json`，需单独复核 PID 1 的停机、启动事件和当前 InvocationID。确定属于本次交接后，在上述两次续办命令中都追加 `--attest-invocation "$INVOCATION_ID"`。计划会绑定事件摘要和实际进程。只接受原停机实例和紧随其后的唯一启动实例，要求零重启、停机时间、数据库卷和独占租约完全一致。定时器必须在续办独占锁内完成新一轮检查。审批前不写启动回执，已有回执不能覆盖。

若中断版本本身缺少此校验能力，可用已验证的新工具包执行上述续办并同时提供 `--interrupted-kit "$TARGET_KIT" --interrupted-manifest "$TARGET_MANIFEST"`，指向当时获批的目标包。新工具包只可复验正在运行的目标，不会替换程序或重启进程。完成后用实际运行包核验。

已完成新范围发布时直接用新包 `verify`。文件混用、遗留待交换文件、部分发布、旧格式中断回执、进程或数据库证据冲突均须停下人工核查。旧格式已完成的交接仍可验证。

后台复核同一项目、授权和修订时保留弹窗中的本地草稿，暂停提交。切换项目、权限撤销、复核失败或修订变化会清除草稿。草稿和变量值不会写入浏览器持久存储。上述上传限额仅适用于受控的集群 Worker，原生 HA 和单机沿用各自的规则。

## 独立授权与撤销

在 Manager 的配置页和 Edge Functions 页查看 Project Worker，使用 Refresh 重新取证。后台登录身份须有现有的管理员访问权限。只读配置仍由原服务器管理通道提供。Worker 不可达或证据失配时拒绝返回历史清单，保留原配置通道。

| 命令参数 | 能力 |
| --- | --- |
| `status` | 现场复核当前授权和项目绑定，无需取回托管密钥 |
| `names` | 仅列用户函数名。已授权版本时可降级到此范围 |
| `versions` | 读取名称和当前、上一版本的模块 SHA256 与对应 ConfigMap 创建时间 |
| `grant` | 先获批 versions，再指定完整写权限集。省略的权限自动收回 |
| `revoke` | 收回全部清单和写入权限，保留已发布函数、配置、审计和原配置只读通道 |

例如，只开放名称时先执行 `project_worker_access names`，审核后再执行以下命令。

```sh
project_worker_access names --approve "$NAMES_APPROVAL"
project_worker_access status
```

变更为版本查看须重新运行 `project_worker_access versions` 并单独批准。不会开放源码、发布、回退、删除、日志、变量、凭据或任何配置字段写入。运行状态为 Ready 表示最近一次授权读取确认了部署就绪，不能替代对业务函数的调用验证。

撤销时先运行 `project_worker_access revoke`。核对计划后执行 `project_worker_access revoke --approve "$REVOKE_APPROVAL"`。撤销仅依赖本机已确认的接入范围和授权记录，无需数据库在线或恢复密钥。生效后新的读取不再返回函数信息。已经打开的页面应刷新以移除先前展示的结果。遇到正在读取、并发变更、断裂的记录链或身份冲突，停止并查明原因。不得强改授权文件。

## 分别批准函数发布和配置修改

先审核 `project_worker_access versions`，再执行 `project_worker_access versions --approve "$VERSIONS_APPROVAL"`。每次 grant 都替换上次写权限，可再次批准 versions 仅收回写入权限。未单独批准的操作均关闭。只授予实际需要的权限。

| grant 参数 | 允许的操作 |
| --- | --- |
| `--allow deploy` | 发布或更新单个用户函数。最多 8 个函数，每个 ZIP 上限 512 KiB，包含 index.ts 和至多 64 个同目录 TypeScript 辅助模块。单个函数含模块封装最多 256 KiB，项目当前用户函数合计最多 768 KiB。发布、恢复和回退均检查实际 ConfigMap 的 1 MiB 上限 |
| `--allow rollback` | 恢复某个函数有记录的上一版本，保留其他模块和当前配置 |
| `--allow undoFirstDeploy` | 另须 rollback。仅当最近一次变更就是新增该函数且原始源仍一致时，允许撤回这次发布，包括恢复空基线。撤回后该函数停止提供服务，保留已发布源 |
| `--allow memoryLimitMb` 或 `--allow workerTimeoutMs` | 修改指定的用户 Worker 内存或生命周期。生效范围是项目内全部用户函数 |
| `--allow settingsRollback` | 另须相应字段授权。只恢复该字段的上一值，保留其他设置 |

Manager 核对身份、授权和修订号后，在预检时检查 ZIP 目录。下列错误返回 HTTP 400，不解压文件，也不生成批准凭据。提示仅展示符合允许字符规则且不超过 80 个字符的名称或路径。超长、含中文或含不允许字符的名称使用从 1 开始的 ZIP 条目序号。路径穿越、特殊文件、加密或损坏的归档仍按无效归档拒绝。

| 预检错误 | 修正方法 |
|---|---|
| `FUNCTION_MISSING_INDEX` | 添加入口文件 `index.ts`，大小写必须完全一致。 |
| `FUNCTION_DUPLICATE_MODULE` | 移除同名副本，或重命名并更新导入。去掉可选外层目录后仍须唯一。 |
| `FUNCTION_INVALID_MODULE_NAME` | 使用小写扩展名 `.ts`，文件主体为 1 至 63 个英文字母、数字、下划线或连字符，首字符不能是连字符。 |
| `FUNCTION_FOLDER_MISMATCH` | 所有文件都在同一个单层目录，目录名与函数名不一致。按提示把目录改为与函数名完全一致的名称，或把全部文件移到 ZIP 根目录。 |
| `FUNCTION_MIXED_LAYOUT` | ZIP 根目录文件和函数同名目录同时存在。把入口和所有辅助模块放在同一层，删除多余的空目录，并同步更新相对导入路径。 |
| `FUNCTION_NESTED_DIRECTORY` | 移除子目录，把入口和辅助模块放在 ZIP 根目录，或一起放进与函数同名的单层目录。 |

辅助模块数不包含 `index.ts` 和可选的同名外层目录。超过 64 个时，后台显示实际数量和上限，接口返回 HTTP 413 和 `FUNCTION_TOO_MANY_MODULES`，字段为 `actualModules` 和 `limitModules`。超限包不会解压，也不会生成批准凭据。

上传大小超限时，后台分别显示本次大小和上限，按字节精确比较。浏览器在选中大于 512 KiB 的 ZIP 时直接禁用预检。Manager 在解压前按 ZIP 目录声明的原始大小计算单函数用量，多个模块还计入 5 字节头、每个模块名及其两个分隔字节。通过目录检查后仍须通过受限解压和内容校验。Worker 按变更后的活跃用户函数计算 768 KiB 总量，同名更新只计算新版本，历史版本和内置入口不计入。三类大小超限分别返回 HTTP 413 和 `FUNCTION_ZIP_TOO_LARGE`、`FUNCTION_SOURCE_TOO_LARGE`、`PROJECT_FUNCTIONS_TOO_LARGE`，错误字段 `actualBytes` 和 `limitBytes` 均为十进制字节数。超限不生成批准凭据。

例如，只允许普通发布和版本回退时，分别执行并审核下面两次调用。

```sh
project_worker_access grant --allow deploy --allow rollback
project_worker_access grant --allow deploy --allow rollback --approve "$RELEASE_APPROVAL"
```

只有 Worker 内存与生命周期授权需要主机管理员审核并发数、外部入口到函数的最短总超时和空闲超时，并提供独立核对的网关配置文件绝对路径及 SHA256。文件须由 root 管理，路径不能包含符号链接。工具复核文件摘要，无法从单个文件推断公网全链路预算。以下计划只授权内存及其回退，会同时撤销此前的发布权限。核对后在相同命令末尾追加 `--approve "$LIMIT_APPROVAL"`。

```sh
project_worker_access grant --allow memoryLimitMb --allow settingsRollback \
  --parallelism "$PARALLELISM" --total-ms "$TOTAL_MS" --idle-ms "$IDLE_MS" \
  --gateway-file "$GATEWAY_FILE" --gateway-sha256 "$GATEWAY_SHA256"
```

首次覆盖限制会同时启用所批准的并发上限。最后一个覆盖项恢复到原始状态时，恢复原启动参数。内存限制乘以并发数再加 96 MiB 须在容器可用预算内。没有硬限制时使用内存请求量。Worker 生命周期必须短于两个网关超时，并在 Pod 终止宽限期内留出至少 5 秒。配置仍有覆盖时不能更换并发或超时预算。未验证网关配置时不要开放这两项。JWT 校验、系统函数、认证策略、密钥轮换、存储后端、桶、租户路径、数据库配置和接管策略均不可通过此入口修改。

### 双节点主机 Nginx 的 Functions 预算

仅适用于已接入协议 2、单个公网 IPv4 直达本机 Nginx、原有 TLS 站点直接代理到登记的 Functions ClusterIP 的部署。先在主机上私下审核完整路由和运行中的 Nginx，再独立确认公网地址、转发层、连接超时和请求时限。存在 CDN、共享 TLS 票据、其他代理、更短的总时限或无法确认的链路时停止。不要复制或上传 `nginx -T` 的输出，里面可能含密钥。

从已审核的接入记录取得 `SCOPE`，从原始站点和完整 `nginx -T` 标准输出分别核对 `SITE_SHA` 和 `NGINX_SHA`。保留三项原始摘要用于复验和回退。`GATEWAY_TOOL` 使用包内的 `scripts/k3s/worker_gateway.py`，已接入的旧协议 2 包也可使用单独校验过的同一脚本。将独立脚本放在仅 root 可写的目录，不能写入原包。

```sh
project_functions_gateway() {
  python3 -IB "$GATEWAY_TOOL" --kit "$KIT" --operation "$OP" --manifest "$MANIFEST" \
    --scope "$SCOPE" --site-sha256 "$SITE_SHA" --nginx-sha256 "$NGINX_SHA" \
    --public-ip "$PUBLIC_IP" "$@"
}
project_functions_gateway prepare
# 审核项目、原始和候选摘要、现有授权修订、资源上限和服务实例后，十分钟内执行
project_functions_gateway prepare --approve "$GATEWAY_APPROVAL"
project_functions_gateway verify
```

仅在 `/functions/v1/` 设定 `proxy_read_timeout`、`proxy_send_timeout` 和 `send_timeout` 各 75 秒。工具先让 Nginx 试加载全套候选配置，逐字比对其他输入，再原子交换并平滑重载同一主进程。原文件保留在加载目录外的 `/etc/nginx/.sbi-functions-$OP-$SITE_SHA`。重载也会更新同一进程的其他站点工作进程。任一步失败都应停止，核对磁盘、备份和实际运行状态。不要强制重载或覆盖并发修改。

复验包括本机与公网 TLS 会话续用、66 秒空闲连接复用、未认证请求返回 401 和项目匿名密钥健康请求返回 200。连接复用只验证公网连接，不能证明上游执行时长。[Nginx 代理超时](https://nginx.org/en/docs/http/ngx_http_proxy_module.html#proxy_read_timeout)限制相邻读写的间隔。只有在已独立确认直连链路没有更短的总时限且复验成功时，才采用 65000 毫秒的总时长和空闲预算、并发 1。以 256 MiB 内存请求、无硬限制和 65 秒终止宽限期为例，允许上限是 160 MiB 和 60000 毫秒。

使用 `verify` 返回的 `gateway.file` 和 `gateway.sha256`，在完整的原授权清单上追加 `--allow memoryLimitMb --allow workerTimeoutMs --allow settingsRollback` 及上述预算参数，重新审核并批准 grant。再运行 `project_worker_access status`。网关和授权步骤都不会自动覆盖 Worker 参数、启用受管入口或发布函数。入口需要在 Manager 中单独预检并确认，变更后须为新修订另做联合恢复点。

回退网关前，先在 Manager 中逐项恢复 Worker 默认值，重新批准不含限制字段、配置回退及预算的原授权。核对 `project_functions_gateway restore` 的计划，再执行 `project_functions_gateway restore --approve "$RESTORE_APPROVAL"`。复核原摘要和公网认证。不要将网关回退当成函数、变量或 Worker 授权的回退。

## 单项授权和适用条件

新版离线包的 `release.json` 同时包含 `inventoryProtocol=2` 和 `controlledServices=1`。每次 grant 都应列出希望保留的全部能力。例如，以下两次调用仅授权修改 Storage 上传上限和恢复该字段。

```sh
project_worker_access grant --allow storage.fileLimit --allow serviceRollback
project_worker_access grant --allow storage.fileLimit --allow serviceRollback --approve "$STORAGE_APPROVAL"
```

| grant 参数 | 允许的操作 |
| --- | --- |
| `--allow auth.emailRate` | General 中的 Auth 邮件发送速率，1 至 1000000 |
| `--allow auth.rateLimits.tokenRefresh` | General 中的令牌刷新速率，1 至 1000000 |
| `--allow storage.fileLimit` | Storage 中的上传上限，1 至 50 MiB |
| `--allow realtime.maxConcurrentUsers` | Realtime 当前租户的在线并发上限，1 至 100000。降低前须有连接余量 |
| `--allow realtimeRecover` | 同时需要 `realtime.maxConcurrentUsers`。仅允许主机在确认官方重建后自动重应用已签名的并发上限。默认关闭 |
| `--allow serviceRollback` | 同时需要相应服务字段授权。只恢复该字段的上一值，原先未显式设置时还原为使用服务默认值 |
| `--allow enableDispatcher`、`--allow restoreDispatcher` | 分别启用受管入口、恢复原入口，保留原验签实现。恢复前须移除受管变量 |
| `--allow setVariable`、`--allow removeVariable`、`--allow rollbackVariable` | 分别设置、移除、恢复受管变量。首次设置的上一状态为空。没有明文读取权限 |
| `--allow logs` | 读取指定函数在当前 Pod 上最近至多 40 条调用的时间与 HTTP 状态码。不能读取原始输出或清空日志 |
| `--allow delete`、`--allow restore` | 分别停用并归档、恢复单个用户函数。保留当前和上版不可变源码。归档名不可直接重新发布 |

- Auth 和 Storage 仅支持原应用节点固定的健康单副本。检查已登记镜像、TLS 连接、应用连接池、数据库余量、存储任务、监听端口和活动请求。确认能容纳额外副本后才允许临时使用零不可用、最多增加一个 Pod 的滚动策略。新副本至少就绪 10 秒，检查服务端点和健康探针后按原值恢复部署策略及最短就绪时间。切换期间可能有新请求到达，应选择业务低峰，避免长上传。检查不通过就停止，禁止强制重启。
- Realtime 必须为原节点上的单实例和唯一启用的 `realtime-dev` 租户。仅更新 `_realtime.tenants.max_concurrent_users` 及更新时间。在同一事务复验数据库身份，并对租户 ID、行版本、原值和其余字段摘要做条件更新。复核运行中实例的缓存、连接、复制槽和健康状态。不会重启 Realtime 或创建第二个复制消费者。首次成功修改后，主机签名回执与 Deployment 注解共同记录目标上限和回退关系。普通配置写入和回退遇到租户更换仍会停止。
- 修改变量和查看调用记录需要受管入口。先单独授权并在后台批准启用。全部用户函数共享变量，能发布代码的人也可能通过函数读取这些值，请按此信任边界分配权限。仅允许大写英文字母开头、由大写字母、数字和下划线组成的非保留名称，最多 63 个字符。值为 1 至 4096 字节的 UTF-8 文本。使用独立不可变 Kubernetes Secret，保留回退引用。检查集群 Secret 读取权限、静态加密和联合备份保管。旧变量仍按原入口处理。
- 删除与恢复均须独立预检。删除函数、移除或恢复变量时，还须输入完整名称。删除只撤下路由和挂载，不清理历史对象。当前支持最多 32 个归档函数和 32 个已登记变量名称。日志来自入口的调用标记，不能用作独立的安全审计证据。

## Realtime 和 Worker 镜像复验

Realtime 和用户 Functions 路由直接核对登记平台的官方清单或索引摘要。仅有标签或配置 ID 不足以证明完整镜像。Storage 在变更前检查当前实例时也支持以下离线转换证明。旧版离线导入若将 OCI 清单转换为 Docker schema 2，仅允许在原登记节点上核验就绪的单实例。核对本机 containerd 容器、Pod UID、仓库、配置和启动时间，只转换已知媒体类型与 JSON 格式，复原的 OCI 摘要必须精确匹配官方发行清单。按顺序流式复核配置和每一层压缩内容的字节数与 SHA256，结束时再次核对运行实例。缺少本机内容、清单变化或实例切换均停止，不拉取镜像、不修改标签、不重启 Pod。

## Realtime 租户重建恢复

官方 `SEED_SELF_HOST` 启动流程可能删除并重建 `realtime-dev`。新租户在恢复完成前使用镜像默认值。需要持续执行已批准上限时，在版本查看通过后，单独审核下面的授权。每次 grant 会替换原有权限，示例只保留 Realtime 修改、自动恢复和服务回退。自动恢复无需服务回退权限。

```sh
project_worker_access grant --allow realtime.maxConcurrentUsers --allow realtimeRecover --allow serviceRollback
project_worker_access grant --allow realtime.maxConcurrentUsers --allow realtimeRecover --allow serviceRollback --approve "$RT_GRANT_APPROVAL"
```

在后台批准一次并发上限修改。新包接入时安装 `sbi-realtime-<OP>.timer`，约每分钟检查一次。没有单独授权或没有已复验的目标值时不执行恢复。实例未变化时只读进程信息，不访问数据库。撤销写入授权也会撤销自动恢复。Manager 无权触发租户配置恢复、指定新租户或提供恢复值。

若双实例的原成员仍在，仅临时 CDC 槽在空闲时退出，按[事件补读与 Realtime 维护](cluster-rollout.md#事件补读与-realtime-维护)单独预览和确认唤起。不要使用下方租户配置恢复命令。配对、拆对与选举另按[拓扑签认步骤](cluster-rollout.md#带见证的-realtime-成员变更和数据库选举)执行。

若只授权了 `realtime.maxConcurrentUsers`，可在原主机运行以下两步。第一次只读预检和 Kubernetes 服务端试运行，已匹配时返回 `state=current`。需要恢复时，核对项目、旧值、目标值和修订号，在 5 分钟内批准同一计划。

```sh
project_worker_access recover-realtime
project_worker_access recover-realtime --approve "$RT_RECOVERY_APPROVAL"
```

两条路径都核对原 Manager 服务实例、项目锁、回执链、数据库身份、登记拓扑的仲裁、一条 TLS 同步流和原接管状态、网关和函数源。必须是同一 Deployment、ReplicaSet、镜像和服务路由下的新进程，且租户与唯一 CDC 扩展在该次官方初始化期间重建。核对启动完成日志、凭据、租户及扩展属性、默认上限、缓存、复制槽和连接余量。不会主动重启 Pod、创建租户、修改启动脚本或开启接管。

租户被原地修改、上限偏离默认值、其他属性漂移、日志已轮转、无法证明启动顺序、身份或授权冲突时停止。旧版回执缺少重建证据时不自动认领。先查阅 `journalctl -u "sbi-realtime-$OP.service"` 和原回执，勿手改注解、凭据或租户表。已有未完成意图时按下方回执流程处理。

成功后修订号前进一次，回退目标保持不变。目标已等于默认值时仅重新登记身份，不更新租户行。完成后用 `project_worker_release verify` 核验，并为新的修订制作联合恢复点。主机签名回执和签发密钥必须单独安全保留。

## 在后台预检和执行

1. 在 Edge Functions 或 Project Settings 的 General、Storage、Realtime、Functions 页查看授权和当前版本。需要有效的管理员会话、可用的审计库、可写的集群策略。恢复会话不能写入。
2. 选择 Review change。核对目标、原值和新值或模块摘要、下一修订号及影响范围。执行端复核集群、命名空间、登记节点、数据库身份、写入口、同步复制、仲裁和网关。滚动发布需要就绪探针、固定节点、零不可用策略和 1 个额外 Pod 的调度余量。HPA 已接管、资源不足或其他操作占用时停止。Kubernetes 服务端试运行不保存变更。
3. 在 5 分钟内用当前管理员密码确认。凭据只在 Manager 验证。计划绑定项目、会话、授权、实际资源版本和本次请求，不能换包或跨人使用。执行程序重新预检、创建或校验不可变源，并用 UID 和 resourceVersion 条件更新指定服务的 Deployment。保留原镜像、鉴权规则、未授权字段、其他用户源码和历史指针。与升级、备份和恢复共用项目及仓库锁。
4. 等待确认。发布后复验身份、服务、所有就绪 Pod、路由、实际镜像、挂载源和联合恢复资产。公网只探测 Auth 健康、无密钥访问函数健康入口被拒绝、匿名项目密钥访问健康入口成功。自定义业务逻辑需要独立验收。回退也必须经过全套审核，不能以回退跳过冲突。

## 回执中断与恢复点

原 Installer 回执保持不变。保留主机 `/var/lib/sbi-inventory-<OP>` 的受保护授权记录、签发密钥、changes 中的变更意图、源身份及复验记录。不要清理历史 ConfigMap 和 Secret。审计及回执不保存函数源码、变量值、管理员密码或数据库凭据。超时、拒绝或连接中断时先检查结果，禁止盲目重试。

若已准备的发布完成而复验回执未落盘，可运行 `project_worker_access reconcile`。此命令只核对现场。确认待补记的目标、摘要和修订号后，执行 `project_worker_access reconcile --approve "$RECONCILE_APPROVAL"`。仅补记与原计划、发布标记、源 UID、路由、身份及关联资源完全一致的成功结果，不重发集群写入，也不恢复已撤销权限。未提交、仍在使用临时策略、租户更新未取得回执、未就绪或证据不足时保留现场并停止。先排查原因，禁止手改回执或强制覆盖。

### 历史中断处理规范

适用于进程中断、响应丢失、旧版本动作已退出维护以及升级后发现未结回执的项目。以事前签名的动作和授权范围确定处理方式。禁止根据当前部署结果重新解释原动作。以下规则不新增签认类型或命令。

1. **保全证据。** 暂停相关发布、控制器重启、后续交接和故障注入。保留原包、原始签名、权限事件、控制器日志、恢复证明和所有未结文件。先只读核查文件归属、清单、签名顺序、前一链头及交接边界。仅有意向、已有准备记录、已有完成记录分别登记。签名损坏、分叉、缺段或有不明后续写入时停止。
2. **先隔离验证。** 用临时签名材料和合成数据复现相同动作、版本边界及中断位置。验证正常完成可复读、重复执行不生效、证据缺失或被替换时拒绝。涉及控制器时，覆盖正常续约、WAL 前进、过期资源版本、字段归属变化和跨任期。不得把真实密钥、原签名文件或业务数据复制为测试夹具。只验证拒绝分支，不能视作恢复成功。
3. **真机复核。** 比对事前授权和执行时效、源 UID、目标摘要、配置修订、服务启动实例、原写主、见证、同步、卷、路由、恢复点和关联成员。控制器换版还须确认两端程序和启动顺序、同一控制器 UID、唯一持有者、连续任期和原始启动记录。正常续约仅容许原校验器已定义的心跳和 WAL 变化。未登记的字段管理者、字段归属拆分、启动记录不符或无法证明执行顺序均为证据冲突。不得重置心跳、改写字段归属或用当前快照替代缺失记录。

| 已确认的状态 | 允许的动作 |
| --- | --- |
| 完成回执已存在 | 复读签名及当前状态，不重复提交。 |
| 普通发布或调度已完成，只有完成回执缺失 | 按上文用原动作的 `reconcile` 预览。全部匹配并独立审批后只补记结果。 |
| 配对、拆对或选举已完成 | 按[拓扑确认步骤](cluster-rollout.md)用同一链头、原计划及相同角色执行 `confirm-topology` 预检。不得重新准备或重放操作。 |
| Manager 升级在已签交接边界中断 | 按本手册的 `resume-upgrade` 条件复核。不得用于控制器换版。 |
| 历史动作已停用、没有匹配计划、执行结果不明或证据冲突 | 保留待办及现有服务，禁止新签、跨动作确认、撤权重装或回写旧快照。仅在取得可独立核验的原始证据且有受支持的同类处理入口后重新审查。缺少入口须明确记录为未解决，不得借用其他动作。 |

4. **结案与放行。** 记录所用原始证据的摘要、核验时间、动作、结果和拒绝原因，不记录密钥。确认过程若被中断，从只读核验重新开始。仅当原链可完整复读、无未结变更、独立复验通过，且权限、同步、恢复点和双实例均符合原审批时，才可按原流程进行下一项变更。控制器换版完成后重新核验，再为下一次选举准备独立基线。无法放行时保留拒绝结果，不标为验收通过。

**无法证明原变更成功时**，将本次验收记录为失败，未结意向仍保留。核对原审批是否包含已验证的回退边界。只有原程序、数据卷、写主、提交进度及授权均能按原流程验证时才可执行对应回退。单独换回二进制不能恢复旧任期。没有可用回退边界时，先核对独立审计归档和原恢复点。恢复点只证明当时的数据状态，不能证明之后的控制器身份。若原始证据永久缺失，应单独评估隔离恢复与迁移，核清恢复点之后的全部新增写入并另行审批切流。不得在原链上把失败记录改为成功，也不得用恢复演练代替原项目的接管验收。

### Functions 滚动发布容量诊断

轻量混合节点的安装下限为物理内存 1664 MiB，运行期间按动作核对可用内存。已登记的双节点 Functions 在仅升级管理程序、沿用原授权且拓扑不变时，两端各保留 384 MiB 运行余量。仍按下述两个时间点采样，核查全部在用 Pod 的内存请求、CPU、Pod 槽、节点压力、归属与部署版本。交接不创建临时副本，签名证据只证明管理交接通过。该检查不适用于新增发布授权或加入见证。

实际滚动发布须重新核对额外副本。若副本请求 256 MiB 且没有内存上限，两端分别需要至少 640 MiB 可用内存，并各有 256 MiB 可调度内存。即使管理程序升级成功，任一条件不足仍会拒绝发布。

本机逐层验算镜像可能占满一个 CPU 核。为避开包含核验工作的 Kubelet 统计区间，每次 Functions 容量检查先静置 21 秒，再间隔 11 秒读取第二份样本。两份样本的 CPU 和内存时间都必须前进。任一份超限、过期、节点身份或可调度状态变化时立即停止。不会取平均值、扣除预检负载或重试到通过。

两份样本均须满足当前 CPU 使用率不超过 75%，加临时副本请求后不超过 90%，可用内存至少覆盖副本内存上限（未设上限时按请求量计算）加 384 MiB。另核对全部命名空间已绑定的 Pod 数量和资源预留、HPA 所有权、Deployment UID 和资源版本。另一个节点的空闲容量不能替代绑定节点的余量。

主机授权命令在标准错误中输出采样时间、CPU 核数及内存 MiB。后台操作在主机上用 `journalctl -u "sbi-changes-${OP}@*.service" --since "10 minutes ago"` 查看 `Functions surge sample` 和 `Rolling update blocked`，依据失败时的数值排查。

合法变更后，`project_worker_release verify` 会校验独立变更链并报告 `newRecoveryRequired=true`。须另行执行联合备份与隔离恢复验证，覆盖当前与历史函数源、配置、凭据引用和业务数据。原恢复点仅证明接入前的版本。即便已恢复字段值或函数内容，新的运行时修订号也不能沿用原 Installer 回执办理降级。本工具不会自动替换恢复基线。

## 恢复原 Manager

仅适用于从未提交过运行时变更、没有待核实回执的接入。若须撤下 Worker 或回退原 Installer，先确认未授权或已撤销，然后运行 `project_worker_release restore` 并审核新的计划。

```sh
project_worker_release restore --approve "$RESTORE_APPROVAL"
```

恢复会核对原始签名回执、启动定义、现有进程、恢复点及项目身份，只移除本次创建且内容一致的 Worker 单元。核验原 schema 68 Manager 后归档授权历史与原回执，重新签认 Manager 实例。此后按原升级手册用原包执行 `installer_upgrade verify`。Worker 接入期间使用 `project_worker_release verify` 做完整复验，常规升级和回退遇到未解除的接入记录将停止。

中断时保留现场。只有已确认两个本机套接字及对应单元完整、未授权、原回执匹配，并且 Manager 处于可证明的服务边界，才可审核恢复计划。发现启动定义、数据库、节点、修订、函数源或服务实例冲突时，不要覆盖、跳过校验或手工创建放行文件。

## 主机权限边界

套接字为 `/run/sbi-inventory-<OP>.sock`，仅 root 和项目原有 Manager 组可连接，权限为 0660。双方通过内核对端凭据核验系统监听进程和 Manager 服务实例。按 [systemd.service 手册](https://man7.org/linux/man-pages/man5/systemd.service.5.html) 的执行前缀规则，`!` 配合 DynamicUser 分配项目专属身份，由固定校验程序自行降权。校验程序不解析客户端命令。它仅向无附加组的低权限子进程传递已过滤的清单，由子进程处理唯一的 inventory 请求。Manager 和子进程均不取得 kubeconfig。

`/var/lib/sbi-inventory-<OP>` 由 root 独占，保存范围、启用证据、逐次授权记录和当前修订。恢复原版后按范围摘要归档。不要删除目录、复用其他项目的服务或设置通用 `CLUSTER_PROJECT_SOCKET_DIR`。
