# V3 一致恢复点

仅限受信任运维人员在隔离管理机操作。入口为 `scripts/install-supabase-node.sh k3s v3 joint` 或下方 Python 命令。此格式覆盖 V3 PostgreSQL 物理基备、同时间线 WAL、Storage 目录及对象、激活的用户函数、回退指针、Manager SQLite 和凭据。每次封装都新建基备，不向旧归档续写。切主或迁移期间禁止执行。已有单机及原生 HA 分别沿用[单机恢复点](local-recovery-points.md)和[原生 HA 区域恢复](ha-region-cluster.md)，不能混用。

Manager 的普通数据库备份按钮和定时任务仍只承诺其原有范围。联合备份需要单独的密钥、受信 Manager 可执行文件和明确停写窗口。不要向 Web 进程分发 kubeconfig、备份密钥或任意 SQL 执行权限。

## 准备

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

仅接受退出码 0 和原子发布的 COMPLETE 回执。回执中的 directory 是该输出目录下的私有子目录。核对 podUID、目标时间、对象版本列表和函数摘要。Manager 在 control/manager.db 内被隔离，原会话已清除。用户源码位于 functions，主分发器、函数回退版本、绑定和运行凭据保存在经过复验的 credentials.enc。原始 Manager 密钥、归档密钥和控制面密钥均未装入包。物理数据库在独立 Pod 中只读暂停，未监听网络，也不自动晋升。归档内的函数不自动执行，不投放至原 Deployment，不直接启用 Manager 或切换入口。

遇到错误应立即停止，保留原件及已记录的故障阶段。失败后没有 COMPLETE 的输出、残留 Pod 或部分写入的专用桶不得接流，核对归属后单独处置，重试须使用新目标。必要时按[常规恢复流程](k3s-v3.md)核实 UID 后清理临时 Pod。不要自动擦除桶、覆盖证据或撤销原有密钥。

## 支持范围

目录清单上限 64 MiB。对象按 6 MiB 分块，最多 10000 块，仍受实际 Storage 和 S3 配置限制。每块和整个对象均计算 SHA-256，按源 VersionId 读取，目标按新 VersionId 逐块复验，并检查全桶版本集合。此流程需要原始集群、账本、绑定、已登记凭据及可用 Storage 工作负载。独立物理主机、全新 K3s 控制面、恢复至另一家对象存储、轮换后凭据不一致及自动业务切流不在本次范围内。

## 在本机复现

使用[本地恢复基线](../audits/architecture-baseline.md)中的受信 SQL、K3s、Supabase 镜像和本地测试客户端 `sbi-ecs:patroni`。两个命令分别创建独立的一次性 Docker 网络，需要可销毁的特权 K3s 实验环境。测试使用真实 Manager 数据库迁移和合成密钥，临时 kubeconfig 传输由实验容器内 kubectl 完成。不要对生产集群执行演练脚本。

```bash
lab=$(mktemp -d)
export SBI_JOINT_MANAGER="$lab/manager"
go build -o "$SBI_JOINT_MANAGER" ./apps/manager/cmd/manager
go test ./apps/manager/cmd/manager
(cd scripts/k3s && python3 -B -m unittest test_v3_joint test_v3_restore test_v3_recovery test_standard_install)
python3 -B scripts/k3s/v3_joint_smoke.py
python3 -B scripts/k3s/v3_joint_smoke.py --witness
```

第一种布局为 V3 single 加独立恢复节点。第二种布局为两数据节点、一见证和第四台非投票恢复节点。验证中创建普通对象和 7 MiB 加 13 字节的对象。备份后覆盖同名文件并写入第二笔订单，检查恢复端仍为第一版，源端仍有新写入。只在断网容器内执行固定的合成函数，核对无令牌请求被拒绝、恢复令牌可以调用。脚本的成功条件包含独立的控制面恢复、加密字段解密和对象版本读回。不要把这些本机演练换算成跨物理机的 RPO 或 RTO。
