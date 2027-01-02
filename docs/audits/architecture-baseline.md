# 部署能力与恢复回归基线

基线为 `f44d0210`。本轮仅在隔离工作树验证，不改变生产项目。详见[入口与依赖审计](architecture-dependencies.md)。升级实现沿用 `5e5f253f`，Compose 历史文件修复沿用 `f44d0210`。

## 只读能力表

项目清单的单机和原生 HA 行，以及 K3s 项目概览，提供可展开的 Capabilities。它只消费现有查询结果，不新增请求、轮询、锁或写操作。节点角色来自已绑定的服务器清单，副本数来自同一集群、命名空间、应用的观测数据。单机只提供服务开关时显示配置意图，实际就绪数未知。原生 HA 不套用 K3s 的接管规则。历史、无权限、数据源关闭、请求失败、缺字段或证据冲突时不授予能力。自动接管显示仅代表控制器报告，操作仍须服务端逐项验证。旧 Agent 的未知字段不能当作零副本或健康状态。

## 依赖路径与夹具索引

| 组 | 安装与升级 | 恢复与回退 | 本轮保护重点 |
| --- | --- | --- | --- |
| S 本机、远程 | Manager install → Provisioner officialtemplate → projectfs → runtime。远程走节点注册和 Agent | dbbackup 的 TestRestorePointDocker、TestModernRestorePointDocker、TestRemoteRestorePointDocker。projectfs 的 TestStageRuntimeFilesRestoreUsesGenerationCAS | TestStartupIdentityDocker 包含本机和注册远程节点、旧轮换记录、修订差异及冲突。TestOfficialTemplateUpdateReplacesOnlyUnmodifiedManagedFiles、TestSameReleaseRepairFromHistory、TestVisitCachedRejectsCorruptionAndLinks 保护自定义函数、用户编辑与缓存 |
| H 原生 HA | hadcs、hapgprimary、haappgateway、hawitness，保留原有控制器 | TestBackupCoordinationEligibility、TestBackupCoordinationResume、TestHandoffRetainsEtcdMemberAndRebindsTLS | ha_recovery_smoke.py 验证同机独立 Docker 节点的区域恢复，物理异机待验 |
| K1 | v3.install(single) → v3_evolve，单机不要求复制流 | v3_single_recovery_smoke.py、test_v3_evolve.py 的取消与提交边界 | 不从节点数推断是否完成演进 |
| K2 | starter_evolve → project_services_smoke.py，主机加 mixed 或 standby | manager_recovery_smoke.py K2、test_project_services.py | 一条登记流，无自动接管。实测 mixed |
| K3 | starter_evolve、starter_controller，保留外置入口和托管入口 | test_starter_evolve.py、test_standard_entry.py、test_project_lifecycle.py | 见证不计入数据副本。入口所有权、HPA、选举与失联保护。manager_recovery_smoke.py K3 另加第四节点恢复 |
| K3D | v3.install → v3_sync，已有集群还可能由 v3_expand 演进 | manager_recovery_smoke.py K3D、v3_recovery_smoke.py、test_v3_restore.py | 两条登记流必须同时匹配，恢复 Pod 只读，不能用读副本补齐 |

## 备份路径

Manager 已认证的 POST /api/projects/{id}/backups → clusterProjects → 项目 Unix 套接字 → project_worker.Project → 备份桥 Unix 套接字 → v3_manager_backup.Backups → v3_recovery.create → source → verify_writer → v3_backup.backup → v3_archive.export → seal → 归档复验 → GET 任务历史。定时任务的 cycle 同样调用 create 或 seal。隔离恢复走 v3_recovery.restore 与 v3_restore，不能将 Manager 历史成功直接算作恢复成功。登录审计也复用 source，复制证据不完整时同样拒绝访问。

测试使用 Go 的真实 Manager HTTP 路由和临时会话、合成绑定、两个临时 Unix 套接字以及隔离 Docker 网络内的 K3s。仅替换 kubectl 传输以连接临时节点。恢复前后在源库写入三条记录，验证目标时间点恢复库只读且仅有前两条，源库保留三条。未使用生产凭据，未验证线上 systemd、外置网关或物理异机 RPO/RTO。

## 复现

按[官方模板与离线构建](../operations/official-template.md)选择受信缓存并生成 SQL，按 [V3 联测](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/k3s-v3.md)准备本地镜像。资源有限时依次执行各个 Docker 测试。临时 K3s 容器需要特权模式，仅用于隔离实验机。测试不会读取宿主机 kubeconfig。

```sh
go test -count=1 ./apps/manager/internal/{httpapi,configuration,install} ./apps/provisioner/internal/{projectfs,dbbackup,compose,server,runtime,officialtemplate}
go test -count=1 ./internal/{hadcs,hapgprimary,haappgateway,hawitness}
npm run lint --workspace apps/web
npm run test --workspace apps/web -- --run src/features/projects src/features/ha --maxWorkers=3
(cd scripts/k3s && python3 -m unittest test_v3_recovery v3_manager_backup_test test_v3_backup test_v3_restore test_v3_archive test_starter_evolve test_project_starter test_project_lifecycle test_project_services test_standard_entry test_v3_manager_snapshot test_v3_expand test_v3_sync)
export SBI_TEST_BACKUP_IMAGE=supabase/postgres:17.6.1.136
go test -tags integration -count=1 ./apps/provisioner/internal/dbbackup -run '^Test(Modern|Remote)?RestorePointDocker$'
go test -tags integration -count=1 ./apps/manager/internal/configuration -run '^TestStartupIdentityDocker$'
python3 -B scripts/k3s/v3_single_recovery_smoke.py
python3 -B scripts/k3s/manager_recovery_smoke.py K2
python3 -B scripts/k3s/manager_recovery_smoke.py K3
python3 -B scripts/k3s/manager_recovery_smoke.py K3D
```

## 本轮证据

目标为基线上的工作树变更。未更改服务器。Manager 与 Provisioner 的 9 个包、原生 HA 的 4 个包通过。前端类型检查与项目和 HA 的 367 项用例通过，K3s Python 扩展回归 157 项通过（除上列命令，另含 test_standard_install、test_project_worker、test_v3_relocate、test_v3_resize、test_v3_reads、test_core_failover、test_v3_evolve、test_compute_reads、test_core_pg、test_v3_failover）。能力表对同一输入复读结果一致，夹具没有改变。未对生产做两次盘点。

| 隔离环境 | 实测结果 |
| --- | --- |
| S | 旧库、新库和远程物理项目名的三个 Docker 恢复用例均通过，覆盖 RLS、离线重启、Storage 和版本化函数。旧库与 K3s 同时导入时第一次初始化超时，独立重跑通过。macOS 对象扩展属性用既有 Linux tmpfs 桥接。另跑真实启动扫描 local 和 remote-a 均通过 |
| H | 从 Supabase PG17 种子和 HTTPS MinIO 打包。源数据库和源对象服务退出后，独立网络上的新客户端和新桶恢复 256 KiB 对象，三台新数据库验证系统号、JWT 绑定、pgsodium、RLS 和两条 TLS 流。主库新写入已在 B、C 读回 |
| K3 | 两个数据节点、一台独立见证、一台非投票恢复节点。Manager 验证归档 12.7 秒，首次异节点只读恢复 8.8 秒，加入版本化对象核对后复跑 18.4 秒。源库 1、2、3，恢复库 1、2。核对用户、刷新令牌数量及 Storage 行，错误密钥 UID 在创建 Pod 前被拒绝 |
| K1 | 独立节点零同步流，真实归档扩展、隔离时间点恢复、首次登记冲突和身份标记丢失保护通过 |
| K2 | 登记 1 条接收流，Manager 路由至已验证归档用时 13.0 秒，隔离恢复至只读查询通过用时 7.4 秒 |
| K3D | 登记 2 条接收流，Manager 路由至已验证归档用时 20.4 秒，独立节点隔离恢复 12.2 秒。停止第二台临时备库后仅余一条流，备份桥拒绝创建新基线，归档集合不变 |
| 冲突反例 | 截短名册、重复接收端、节点 UID/IP 不符、非 TLS、异步、错误复制用户、WAL 或系统编号不符均阻断。缺流反例还断言不会进入首次凭据登记 |

以上时长是本机小样本，含测试进程启动开销，未计入部署和业务切流。测试使用 Docker Desktop arm64，初始化文件来自 `self-hosted/v0.8.7`，完整模板校验值为 `32ee0e8864cf3a67fa320abf58dfdf91a772210689ee89bb6343a91015baec8d`。K3s 测试使用同一清单的现成 SQL 缓存，没有向工作树写入模板。以下是本机 Docker 镜像 ID，不能替代生产节点实际镜像证明。

| 镜像 | 本机 SHA-256 |
| --- | --- |
| rancher/k3s:v1.34.5-k3s1 | `998f4db28a13143ada759690b554c5d8c1814ac03f77c1bdd78bbd73875a1379` |
| supabase/postgres:17.6.1.136 | `f371b5f3f2ac0a05703f33d6e6134515fb2498cab708fb948a0aeb7481467c00` |
| public.ecr.aws/supabase/postgres:17.6.1.156 | `ca7871b587ca2c401ac0f325df6249c9aa0d25647ded34631158efc51176767f` |
| supabase/gotrue:v2.199.0 | `85c8323c05854ba911a8b2968c513e7e1b4cf7ebf75a30124ae923e7127cf01f` |
| supabase/storage-api:v1.60.4 | `c8eb9858eafec891a97c27125470aaad54703c3f4eb4d55ca7f1bf6c6411febf` |
| supabase/realtime:v2.102.3 | `aa1c92c0cf326007563641730ec9da9c60478caa6853887775365fa2c097a471` |

回退展示时移除 Capabilities 组件即可，原查询仍然有效。复制校验冲突时暂停新的备份，保留旧归档、身份回执和现场。按登记拓扑修复后重新验证，不通过缩短名册或重新登记规避冲突。本轮不迁移日志格式、不改 SQL 角色和现有恢复点。

## 原生 HA 复现与边界

在隔离的本地 Docker 上准备 [HA 种子镜像](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md) 并标记为 `sbi-ecs:seed`。准备本地 `sbi-ecs:patroni` 客户端镜像（含 psycopg2、PG17 客户端工具）、上述 K3s 演练使用的 MinIO 及支持 -addext 的 OpenSSL。依赖目录仅提供 Python 模块，在 Linux 容器内只读使用。禁止把凭据目录当依赖目录。按顺序执行。

```sh
lab=$(mktemp -d)
python3 -m pip install --only-binary=:all: --target "$lab/deps" boto3==1.40.74
SBI_DR_DEPS="$lab/deps" python3 -B scripts/ha_recovery_smoke.py
go build -o "$lab/manager" ./apps/manager/cmd/manager
REGION_MANAGER_BIN="$lab/manager" python3 -B scripts/test-ha-region.py
python3 -B scripts/test-ha-rebuild.py
python3 -B scripts/test-ha-region-archive.py
python3 -B scripts/test-ha-recovery-chain.py
```

本轮 seed 和 patroni 镜像 ID 分别为 `e32bd6634006459486ccdd9d5e553f17124cba7750e5c4dbdb0a384e8159758b` 和 `d6427362205fcba5837fadf1c31f62dc632feb44e3acf8dd7186529e1e580405`。使用 hapgseed/seed.sh 创建独立源主库，合成 Storage 目录表及业务行，真实传输对象和物理备份。传递打包时固定的摘要，独立验证目标系统号和密钥。错误系统号必须在写目标桶前停止。固定主库模式下只测试区域包还原、重建和停止。未启动 Patroni 自动接管、应用入口或公网切流。控制面加密恢复另用本次构建的 Manager 和合成 SQLite 库测试，不代表与业务包处于同一恢复点。

首次实测通过 pg_verifybackup 后主库退出。PG17 控制文件报告 max_prepared_xacts 和 max_locks_per_xact，需映射回完整的配置项名。重建与归档试回放均修正读取逻辑，缺项、重复和非数字拒绝启动。归档试回放分支由脚本回归覆盖。保留旧归档、独立摘要和原密钥，禁止沿用已失败的重建尝试直接切流。

K3 目标为同一隔离 K3s 中新的非投票节点，复制备份仓库到独立目录，保留原始集群与命名空间 UID 绑定。在同一 HTTPS MinIO 服务中分别使用启用版本的源桶、备份桶和空目标桶。通过 Storage API 上传 BGSGS 布局的单块对象，保存来源和备份版本号，将系统号、物理清单摘要、时间线与目标时间关联到回执。核对恢复库中的对象路径与版本后，调用 storage_recovery.cjs 的 verify 和 stage，按备份版本读回，条件新增至新桶并校验长度和 SHA-256。这里只覆盖支持的布局，不代表通用多块或独立 S3 故障域。原应用的 Auth、Storage、Realtime 前后检查与恢复库的只读查询分开执行。跨物理主机、全新控制面、独立故障域、完整函数与 Manager 联合恢复仍需专项验收。不能用修改 UID 或重登记跳过这些边界。
