# V3 一致恢复点

定期验证已登记的恢复点请参见 [V3 联合恢复演练](v3-joint-drill.md)。

仅限受信任运维人员在隔离管理机操作。入口为 `scripts/install-supabase-node.sh k3s v3 joint` 或下方 Python 命令。此格式覆盖 V3 PostgreSQL 物理基备、同时间线 WAL、Storage 目录及对象、激活的用户函数、回退指针、Manager SQLite 和凭据。每次封装都新建基备，不向旧归档续写。切主或迁移期间禁止执行。已有单机及原生 HA 分别沿用[单机恢复点](local-recovery-points.md)和[原生 HA 区域恢复](ha-region-cluster.md)，不能混用。

Manager 的 **Backups** 页面在 V3 备份桥配置完成后提供 **Create joint recovery point** 和 **Restore isolated copy**。原 **Create backup**、定时任务、历史数据库备份和独立恢复服务保持原有范围。联合操作需要单独的密钥、受信 Manager 可执行文件和维护窗口。不要向 Web 进程分发 kubeconfig、备份密钥或任意 SQL 执行权限。

## Manager 接入

先按[项目工作进程](../../deploy/cluster-projects.md)绑定项目套接字及 backupSocket。使用同一发行版的 Manager、project_worker、备份桥和联合恢复模块。备份桥服务模板位于 `scripts/k3s/v3_manager_backup@.service`。在原有写入授权 `--allow-backup --kubeconfig /绝对路径` 基础上，通过 BACKUP_OPTIONS 增加 `--joint-profile /etc/sbi/manager/joint.json`。保留原有的 --repo、--state、--binding 和项目专用组。ProtectSystem=strict 下通过对应实例的 systemd drop-in 仅为备份库、联合目录和在线 SQLite 所在的专用目录配置 ReadWritePaths。服务目录及密钥保持私有。仅安装标准包不会自动启用此能力。

配置示例如下。逐项从已有受信登记记录填入真实值。identity 必须与 v3_recovery.bind 的六个字段完全一致。恢复节点必须是集群内独立、非控制面、可调度的工作节点，检查名称和 UID。省略整个 restore 字段可仅开启备份。references 和 references_sha256 可以同时省略。

```json
{
  "identity": {
    "operation": "<登记的操作 ID>", "name": "shop", "namespace": "shop",
    "cluster": "<kube-system UID>", "namespaceUID": "<项目命名空间 UID>", "keysUID": "<pg-keys UID>"
  },
  "manager": "/opt/sbi/bin/manager",
  "binding": "/etc/sbi/manager/binding",
  "database": "/srv/manager-state/manager.db",
  "master_key": "/etc/sbi/manager/master",
  "control_key": "/etc/sbi/recovery/control",
  "key": "/etc/sbi/recovery/archive",
  "tenant": "shop", "bucket": "shared-objects",
  "directory": "/srv/sbi-joint/shop",
  "references": "/etc/sbi/recovery/refs.sql", "references_sha256": "<已审批的摘要>",
  "restore": {"node": "recovery-1", "uid": "<节点 UID>", "destination": "sbi-restore-0123456789abcdef"}
}
```

配置、绑定、密钥、SQL 及**实际在线 Manager 数据库**默认要求 0600、无链接、备份桥运行用户所有。联合目录预建为 0700，和数据库备份库及账本目录互不嵌套。不得把旧 SQLite 副本配置成在线库。策略变更后须重新加载备份桥进程。

对 systemd 标准 Manager，root 进程可以指定 `/etc/sbi-standard-manager/binding` 和实际路径 `/var/lib/private/sbi-standard-manager/manager.db`。仅在服务运行、DynamicUser 和状态目录匹配、凭据投影和主密钥一致时接受。数据库、WAL、SHM 和 worker 锁必须是动态用户的 0600 单链接文件，服务持有全部文件和独占锁。发现 PID、启动时间、属主、文件或绑定变化立即停止。保留原属主、目录权限和挂载隔离。服务重启后须重新核验并加载备份策略。

### 阿里云 OSS 最小只读权限

新建的专用 ROS 桶为默认租户授予指定版本读取权限。已有共享桶从运行中的 Storage 核对桶名、租户、实际 RAM 用户和归属账号，单独审核增量策略。下列命令仅输出 JSON，默认仅包含该桶的 `oss:GetBucketVersioning`。明确提供 `--tenant` 才增加该前缀下的 `oss:GetObjectVersion`。保留原策略，无需更换应用密钥、重建资源栈或授予列举和删除历史版本的权限。

```sh
python3 -B scripts/k3s/aliyun_permissions.py joint-storage --account "$BUCKET_OWNER" --bucket "$BUCKET" --tenant "$TENANT_ID"
```

即使目录为空，源桶也必须返回 `Enabled`。403 表示无法确认状态。开启[桶版本控制](https://help.aliyun.com/zh/oss/user-guide/overview-78/)会影响所有租户，此后只能暂停，历史版本可能产生费用。需单独获准，Installer 不会自动开启。首次联合备份还会按版本号试读数据库目录中每个对象，旧对象没有有效版本号时停止，不重写文件。

- 在维护窗口确认联合备份。备份桥新建物理基备并固定对象版本，随后对在线 SQLite 取得写保留锁，在 PostgreSQL 17 同一事务中按 OID 顺序锁定非系统普通表和分区表。SHARE 锁允许查询，阻止表写入。取得锁后切到只读模式，同时读取恢复时间、目录和已批准的业务引用并核验所有锁。锁等待上限 5 秒，整个 PostgreSQL 事务上限 30 秒。事务回滚、会话断开或数据库超时会释放锁。SQLite 连接在成功或异常退出时释放写保留锁。项目工作进程还会在联合任务期间拒绝部署、配置写入和密钥变更。
- 自动协调仅覆盖上述写入。禁止并发 DDL、外部部署、直接写桶、其他控制器变更和绕过数据库的写入。数据库写锁不覆盖整个对象复制过程。对象或引用在最终检查中发生变化会导致任务失败。失败后不自动退回数据库备份。保留部分输出，检查同一操作 ID 的状态后再处理。
- 只有经验证的联合恢复点提供隔离恢复。管理请求只传 scope 和恢复点编号，路径、目标桶、主机、密钥和 SQL 均由主机策略决定。恢复到预置的独立空版本桶和只读 Pod，源服务持续工作。核对 `directory/restore-<恢复任务ID>/COMPLETE`。已使用的桶须保留，再次演练前配置新目标。禁止直接接流。
- 密文为 `directory/<恢复点ID>.enc`，回执在 `repo/joint-points/<恢复点ID>/checkpoint.json` 的 data 中。另行保管密文、回执及原密钥。历史仅展示最近 50 条。关闭联合能力时去掉 --joint-profile 并重启空闲备份桥，保留文件和旧任务。

### 接入既有备份

数据库 set-* 继续使用[原有流程](k3s-v3.md)。早期 joint pack 生成的联合包可以继续用下方 CLI 恢复，也可停用空闲备份桥后离线登记。将原包复制到联合目录，文件名为原始受信 SHA-256 的前 32 位加 `.enc`，不得覆盖已有文件。用同一备份桥命令、同一运行身份和配置，额外传入 `--register-joint-receipt /原始私有回执.json`。回执为原封装命令成功时输出的 JSON，含 phase、sha256、ref、objects、target。登记会验证在线写主、原身份回执、加密包、业务查询、控制面及对象完整性，成功后退出，再启动备份桥。不要根据待导入文件重新计算授权摘要。

## 运维命令准备

1. 确认项目、集群和命名空间 UID、投票名册及不可变 Secret 与登记记录一致。两数据节点需要一条同步 TLS 流，三数据节点需要两条。见证不计入流数。保留原始账本、数据库身份回执和旧归档。恢复仍须在原集群身份下运行，不能修改 UID 或补登记来接管新集群。
2. 确认 Storage 使用 HTTPS S3、明确租户前缀和已启用版本的桶。对象键须为租户、桶 ID、对象路径和 Storage 版本 UUID 的组合。读取需要列桶版本和按版本读取权限。没有对象版本、元数据冲突或不支持条件写入的后端必须停止。不要把未启用版本的历史对象当作可验证版本。
3. 使用本次构建且来自受信发布的 Manager。三个不同的密钥各为 32 随机字节的标准 Base64。使用实际的 Manager master，另外两把为独立保管的控制面恢复密钥和联合归档密钥。不得重建丢失的密钥。目录 0700、文件 0600，归运行用户所有。绝对路径，不接受符号链接或硬链接。源仓库、账本、新归档和输出分开。临时空间须能容纳基备、WAL、所有对象、临时明文和密文副本。使用加密暂存卷，禁止打印任何凭据。
4. 排空业务、对象、部署、轮换和控制面写入，并保证整个封装窗口内停写。命令不负责摘除流量。`--writers-drained` 是操作员声明。程序在共同时间点短暂持有 SQLite 写保留锁，锁竞争、进行中的操作或前后核验失败都要停止。
5. Manager 绑定、token、主密钥和数据库必须来自同一次安装。标准 systemd 安装的原始 binding、token、master 在 `/etc/sbi-standard-manager`。使用原始 binding 时会核对同目录 token 和仍可见的 systemd 凭据。DynamicUser 的状态目录可能经由符号链接映射。应在停写后使用 SQLite 备份接口从已确认的真实数据库生成私有一致副本，保持原库冻结至封装结束。不得只拷贝活跃的 .db 文件，不要修改服务目录的属主或权限。
6. 建议提供独立审阅的业务引用 SQL 文件及固定 SHA-256。文件只含一个返回确定性 JSON 的只读表达式，按稳定主键排序，不含分号或反斜杠。例如 `(SELECT json_agg(to_jsonb(i) ORDER BY id) FROM public.invoices i)`。恢复需要再次提供同一文件和摘要。归档不会提供可执行 SQL。省略这两个参数时仍恢复完整物理库并核对 Storage 目录，不声称核验了应用特有的业务关系。

## 封装

以下 Bash 变量由操作员从可信登记记录、密钥托管和已复核的部署中提供。不要把密钥内容写入参数。标准 Manager 示例路径需根据安装位置调整。

```bash
umask 077
v3=(python3 -IB /opt/sbi/scripts/k3s/v3.py joint)
common=(--state "$STATE" --authorize-cluster "$CLUSTER_UID" --kubeconfig "$KUBECONFIG"
        --manager /opt/sbi/bin/manager --binding "$BINDING" --master-key "$MASTER_FILE"
        --control-key "$CONTROL_FILE" --key "$ARCHIVE_FILE"
        --bucket "$SOURCE_BUCKET" --tenant "$SOURCE_TENANT"
        --references "$APP_SQL" --references-sha256 "$APP_SQL_SHA256")
"${v3[@]}" pack "${common[@]}" --repo "$REPOSITORY" --database "$MANAGER_DB" \
  --bundle "$NEW_BUNDLE" --writers-drained
```

成功返回 sealed、恢复点编号、数据库 UTC 时间、对象数和密文 SHA-256。独立保存回执，安全转移归档和三把密钥，密钥不得放入归档。不要在恢复时临时重算文件摘要作为授权。失败可能留下已经验证的常规数据库基备，不能将它当作完整联合包。恢复时不要求能访问原数据库目录或旧对象内容。

## 隔离恢复

在原集群选择独立、已就绪且已预载匹配镜像的节点。由受信任操作员预先创建独立空版本桶，名称为 `sbi-restore-` 加 16 到 40 个小写十六进制字符。目标使用相同的 HTTPS S3 服务和已绑定的 Storage 身份，须限制为专用目标桶的条件新增、分块上传、取消自己的上传、列版本、读取和核验权限。禁止并发写入。不要授予删除源对象权限。目标目录必须不存在。

```bash
"${v3[@]}" restore "${common[@]}" --bundle "$TRANSFERRED_BUNDLE" --sha256 "$TRUSTED_SHA256" \
  --node "$ISOLATED_NODE" --destination "$EMPTY_VERSIONED_BUCKET" --output "$NEW_OUTPUT"
```

仅接受退出码 0 和原子发布的 COMPLETE 回执。回执中的 directory 是该输出目录下的私有子目录。核对 podUID、目标时间、对象版本列表和函数摘要。Manager 在 control/manager.db 内被隔离，原会话已清除。迁移 066 起，校验程序还会用原主密钥和每个账号的 ID，分别验证已启用及待确认的验证器密文，包括已停用账号。旧版目录只在迁移号与旧字段结构一致时沿用原校验。字段缺失、密钥错配或密文无法归属时停止。请核对原始归档与同一安装的密钥，禁止清空 MFA、重写角色或解除隔离来跳过验证。用户源码位于 functions，主分发器、函数回退版本、绑定和运行凭据保存在经过复验的 credentials.enc。原始 Manager 密钥、归档密钥和控制面密钥均未装入包。物理数据库在独立 Pod 中只读暂停，未监听网络，也不自动晋升。归档内的函数不自动执行，不投放至原 Deployment，不直接启用 Manager 或切换入口。

遇到错误应立即停止，保留原件及已记录的故障阶段。失败后没有 COMPLETE 的输出、残留 Pod 或部分写入的专用桶不得接流，核对归属后单独处置，重试须使用新目标。必要时按[常规恢复流程](k3s-v3.md)核实 UID 后清理临时 Pod。不要自动擦除桶、覆盖证据或撤销原有密钥。

## 支持范围

目录清单上限 64 MiB。对象按 6 MiB 分块，最多 10000 块，仍受实际 Storage 和 S3 配置限制。每块和整个对象均计算 SHA-256，按源 VersionId 读取，目标按新 VersionId 逐块复验，并检查全桶版本集合。此流程需要原始集群、账本、绑定、已登记凭据及可用 Storage 工作负载。独立物理主机、全新 K3s 控制面、恢复至另一家对象存储、轮换后凭据不一致及自动业务切流不在本次范围内。

## 在本机复现

使用[本地恢复基线](../audits/architecture-baseline.md)中的受信 SQL、K3s、Supabase 镜像和本地测试客户端 `node:24-alpine`。每次演练均创建独立的一次性 Docker 网络，需要可销毁的特权 K3s 实验环境。测试使用真实 Manager 数据库迁移和合成密钥，临时 kubeconfig 传输由实验容器内 kubectl 完成。不要对生产集群执行演练脚本。

```bash
lab=$(cd "$(mktemp -d)" && pwd -P)
export SBI_JOINT_MANAGER="$lab/manager"
go build -o "$SBI_JOINT_MANAGER" ./apps/manager/cmd/manager
go test ./apps/manager/cmd/manager
(cd scripts/k3s && python3 -B -m unittest test_v3_joint test_v3_restore test_v3_recovery test_standard_install)
python3 -B scripts/k3s/v3_joint_smoke.py
python3 -B scripts/k3s/v3_joint_smoke.py --witness
python3 -B scripts/k3s/v3_joint_smoke.py --manager --witness
```

可选 --single-checks 在加入其他节点前复验重复安装、备份归档和只读 PITR。--manager 同时输出恢复点、源库观测时间、点龄和认证恢复任务耗时。任务耗时不含后续独立核验和业务切流。默认布局为 V3 single 加独立恢复节点。--witness 使用两数据节点、一见证和第四台非投票恢复节点。--manager 经 Go 认证路由和两个 Unix 套接字发起联合备份与恢复。在测试中延长持锁观察窗口 6 秒，验证写入被阻断，随后确认写入恢复。还会验证独立回执登记及篡改拒绝。验证中创建普通对象和 7 MiB 加 13 字节的对象。备份后覆盖同名文件并写入第二笔订单，检查恢复端仍为第一版，源端仍有新写入。只在断网容器内执行固定的合成函数，核对无令牌请求被拒绝、恢复令牌可以调用。脚本的成功条件包含独立的控制面恢复、加密字段解密和对象版本读回。不要把这些本机演练换算成跨物理机的 RPO 或 RTO。

### 组合验收

使用上面的 `--manager --witness` 组合。安装和演进结束后先释放实验安装器的写锁，重新比对提交的账本，再让 Manager 通过正式读锁发起备份。发生冲突时中止，不重试写入。验收在备份前启用管理员 TOTP，创建审计员和告警阈值。恢复后只读核对账号、角色、MFA、配置修订号及会话清理，不启动隔离库。

Manager 测试进程及两个管理套接字退出后，在原实验项目内通过独立的应用 Service 测试密码登录、用户订单写入及读取、匿名 RLS 隔离、用户函数和 Realtime 心跳。前后核对写入口和同步流。该检查覆盖管理面离线期间新建的应用请求，不代表公网网关、长连接跨故障保活、跨物理机切换或云主机自动购买已通过。


### 本机验收记录 · 2026-12-26

在同一台 Docker Desktop 上复用离线镜像，使用 K3s v1.34.5+k3s1 的两个数据节点、一个见证及一个独立恢复节点。测试分段完成。安装器写锁与备份读锁的冲突由实验脚本释放安装锁后再交接解决。生产锁保持原样。启用项目审计后，备份进度查询曾尝试在 SQLite 停写期间记录告警，返回 503。已将运行中的联合备份历史查询改为只读，仍返回当前告警，由后台监控或后续查询持久化。复验前比对了原账本、写主、签名身份、订单、对象和恢复 Pod 数量。

- Manager 联合备份和隔离恢复走认证路由和两个 Unix 套接字。确认数据库、Storage、Manager 写屏障生效和解除，备份后新增的订单和对象版本仍在源端。恢复端核对了原对象内容、大对象长度、函数代码、凭据、管理员 MFA、审计员角色、告警修订和会话清空。转移副本被改动后，校验在启动新恢复 Pod 前停止。
- 实验 PostgREST 关闭了数据库通知监听，新增测试表后返回 PGRST205。按 UID 和资源版本刷新实验 REST 后，单独完成离线业务探针。脚本现将刷新放到实验建表后、备份前。结束时重新核对同步流、数据库身份、项目账本和订单。未重跑整套演练。
- 云扩缩容仅回归授权、防重购、价格漂移和节点保护。云服务商实购、物理断电、跨宿主机恢复和公网切流仍需独立验收。保持现有入口、控制器和旧备份读取路径，未退役历史兼容代码。

### 自动接管期间的联合恢复点

配对控制器运行时，每次复验都要核对本地控制器实例、配对 Secret、持有者和任期。仅允许健康 watch 状态的 WAL 刷盘位置单调前进。本地记录和控制器记录分别与上次观测比较，再向同一数据库核实写主、时间线、见证租约和登记的同步副本。单机和没有配对控制器的项目仍要求原账本一致。

有见证或已启用接管的物理恢复点使用数据库容器内的 postgres 系统用户。操作前核实原认证文件、数据库系统标识和已有复制权限。备份独占锁内，临时将唯一的本机复制规则从 `local replication sbi_stream trust` 替换为 `local replication postgres peer` 并热加载。网络规则及同步副本认证保持原样。备份仍使用流式 WAL 和 SHA256 清单。完成或正常报错后恢复原文件并复验，成功后才能发布。不会按客户端名称排除连接，任何额外的 sbi_stream 连接仍将触发拒绝。

若认证文件被替换、摘要变化或恢复未确认，停止操作并保留现场。进程被强制终止或主机断电时，退出处理可能没有执行。先核对原写主、容器身份、/tmp/v3-hba、/tmp/sbi-physical.* 中的原文件和受管规则，再由管理员复核实际加载状态。不得覆盖并发修改、放宽副本数量或停用控制器来继续备份。

本机验收使用支持 TLS 1.3 的 Python，沿用前述离线镜像和 Manager 二进制，在仓库根目录运行 `python3 -B scripts/k3s/v3_joint_smoke.py --witness --drill --watch`。K3s 中只登记两个数据节点和一个见证节点。恢复前后核对三台节点的名称和 UID，同时检查控制器任期、WAL 前进和原认证文件。恢复端使用集群外的 Docker 容器，通过固定双方证书的本机 TLS 通道接收恢复数据。PostgreSQL 不联网，临时 MinIO 和校验客户端共用隔离网络，源集群的恢复桶必须保持为空。

监控只把使用登记复制角色、TLS 和网络连接的流计入副本数和延迟。连接预算仍统计全部 WAL 发送进程。隔离恢复使用独立的 `/work/hba`，只允许本地 supabase_admin，复验时检查唯一认证规则、只读暂停状态、无网络监听和无上游连接。源端临时规则位于数据目录以外，不随物理备份转移。

实验中的配对登记使用真实 K3s 节点和控制器，宿主机服务安装由测试替身代替。验证同版本 Worker 单元重绑定和配置预检时不写生产授权。同版本交接实验将本次签名恢复报告、加密归档、业务摘要及见证身份交给 `test_worker_release` 的临时授权账本，复验签名、授权、配置和函数历史。宿主机 root 文件属主检查在实验中使用当前用户的私有目录。中断恢复另由该模块验证。


仅在新建的实验节点创建 Pod 前，按发行清单验证 PostgreSQL 标签目标和配置摘要后登记仓库摘要。已运行的节点只读取证。缺失仓库摘要、裸配置 ID、冲突标签、容器或节点身份变化均停止。数据库所在节点须能读取本地 CRI 和对应的 containerd 内容，校验平台清单、配置和每一层。转换清单还须能按原顺序还原官方 OCI 摘要。Docker 目的端独立核对指定平台的清单摘要，不得用索引摘要或配置 ID 替代平台清单。源端和恢复端必须明确使用同一受审 PostgreSQL 构建。
