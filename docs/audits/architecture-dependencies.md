# 架构依赖审计 0.3

基于 `f44d0210` 与本轮改动。参见[恢复基线](architecture-baseline.md)和[原 V3 计划](../superpowers/plans/2026-12-17-v3-elastic.md)。表中的在用表示有明确可达的入口，不推断某台服务器已启用。仅兼容表示历史状态仍可能进入该路径。仅演练表示隔离验证代码。待证项不能用于授予操作权限。文件路径分别相对 apps、scripts、scripts/k3s 或 deploy。

## 从外部入口追到运行时

| 状态 | 入口 | 实际依赖和保留理由 | 证据与边界 |
| --- | --- | --- | --- |
| 在用 S | install-supabase-manager.sh → docker-compose.yml → Manager install | Provisioner officialtemplate → projectfs/template.go、history.go → runtime/reconcile.go → compose。离线重启与回退仍需要本地缓存、历史及用户函数 | projectfs、runtime、officialtemplate 及 dbbackup 集成测试。轻量和标准均不依赖 K3s |
| 仅兼容 S | 旧项目启动及恢复 | configuration/backup_identity.go → dbbackup/migration.go、compose/backup_identity.go。保留旧 JWT 设置核对、旧轮换记录与修订一致性检查 | TestAutomaticIdentityUpgradeStopsOnConflict、TestStartupIdentityDocker。已登记后不按旧库重登记 |
| 在用 S 远程 | install-supabase-node.sh → Provisioner NewNodeRuntime | internal/nodeapi 的 MigrateIdentityPath 和 BackupRoute。mTLS、节点头、拓扑代、逻辑项目及物理目录绑定，远程不可达不能切本地 | server/node_test.go 的 TestNodeBindingRejectsWrongIdentitiesBeforeBackend、TestBackupNodeBindsEveryRequest，TestRemoteRestorePointDocker |
| 在用 H | Manager registerHAPreflight、install-ha-management.sh、install-ha-witness.sh | hadcs、hapgseed、hapgprimary、hawitness、haappgateway。原生 HA 独立登记及选主，不走单机身份扫描 | 基线 Go 包及 seed.sh。K3s 见证不能替代此处的仲裁 |
| 在用 H | install-ha-backup.py → systemd/supabase-ha-backup@.timer → 同名 service | migrate-ha-postgres.py --online-backup 只做数据库备份。install-ha-region.py 的 region、archive、guard 定时单元分别调用 ha-site、ha-region-archive、ha-guard | test-install-ha-backup.py、test-install-ha-region.py、test-ha-region-archive.py。单库点不可直接用于对象联合恢复 |
| 在用 H | ha-region-cluster.py pack / restore → ha-rebuild.py start / inspect / stop | migrate-ha-storage 的 S3 和目录校验、PG17 基备及 WAL、独立清单摘要、目标回执和密钥。ha-region.py 的 Manager 恢复另走加密控制面包 | test-ha-region-cluster.py、test-ha-rebuild.py、test-ha-region.py。PG17 的两个 xact 标签同时影响重建与归档试回放 |
| 在用 K | Manager router.go → ProtectAPI → cluster_projects.go 的 GET、POST backups | 绑定项目 → Unix project_worker → 配有 backupSocket 时调用 v3_manager_backup.operation → 独立 Backups → v3_recovery.create。loginReport 共用源校验。v3_rotation 复用桥 Handler | manager_recovery_smoke.py、v3_manager_backup_test.py。HTTP 202 仅表示已受理，须核对同一任务的 verified 和独立恢复 |
| 在用 K | Backups 页面 → 同一认证 API 及双套接字 → v3_manager_joint.Policy | 由 --joint-profile 显式授权。v3_joint_cut 取得短事务写锁，v3_joint 复用现有归档与隔离恢复流程，恢复前校验主机保管的回执和独立目标 UID | v3_joint_smoke.py --manager、TestDisposableManagerJoint。仅恢复到隔离副本，不能替代切流验收 |
| 在用 K | install-supabase-node.sh k3s v3 recovery、sbi-v3-backup@.service | v3.py → v3_recovery.main，watch 循环 cycle → create / seal，手动 restore → v3_archive.verify → v3_restore。CLI 和 Manager 共用仓库锁 | test_v3_recovery.py、test_v3_archive.py、test_v3_restore.py。常驻 watch 不依赖 systemd timer |
| 在用 K1/K2/K3 | standard_install、project_servers、sbi-project-servers.service、sbi-starter-ha@.service、sbi-starter-peer@.service | v3.install、v3_evolve → starter_evolve、starter_controller。watch 与 controller-peer 需要实际投票名册。增加见证不会多出数据库流 | test_starter_evolve.py、test_project_starter.py、test_project_lifecycle.py。K2 不能自动接管 |
| 在用 K3D | v3.install、v3_expand、sbi-v3-ha@.service | v3_sync、core_pg、core_failover。迁移后以登记成员和当前任期确定主备，要求全部登记流 | test_v3_expand.py、test_v3_sync.py、K3D 实测缺流阻断 |
| 在用 离线 | standard_airgap/installer.py 的 sources → aliyun_boot.sources 加显式模块和部署模板 | 基础包选入 v3、project_worker、starter_evolve、备份及恢复链、sbi-v3-backup@.service 和校验过的 SQL。标准包再加入 v3_manager_backup 等 | test_standard_install.py 解包并在独立目录执行导入，检查演练文件未入包。不要用全目录复制替代 |
| 待证 部署 | deploy/cluster-projects.md 可选 backupSocket、v3_manager_backup@.service | 1.2 已将备份桥单元和联合模块列入标准包白名单。仍需核对目标机的单元、组、套接字、仓库挂载、在线 SQLite 身份和 kubeconfig | 本次验证两个真实临时套接字，没有验证线上 systemd。不能因定时任务可用就推定手动入口可用 |
| 待证 历史入口 | install-supabase-node.sh k3s core-failover、deploy/sbi-core-failover.service | 仍可从 CLI 和 systemd 到达。旧部署数量未知，与 v3 watch 是否同时启用需逐机查证 | test_core_failover.py。保留入口，禁止并行启用第二个选主器 |
| 仅演练 | manager_recovery_smoke.py、manager_recovery_verify.py、manager_recovery_object.cjs、ha_recovery_smoke.py、ha_recovery_client.py | 临时网络、合成项目、独立桶、测试路由和故障注入 | 不接受生产项目作为恢复目标，不由后台任务调用 |

## 与既有 V3 计划对照

| 原阶段 | 当前依赖 | 回归入口及未闭合范围 |
| --- | --- | --- |
| P0 调度与连接 | v3_apps、v3_pool、v3_metrics | v3_smoke.py。应用健康不证明备份完整 |
| P1 同步及路由 | core_pg、v3_sync、v3_route、starter_evolve | test_v3_sync.py、test_starter_evolve.py。没有引入第二套控制器 |
| P2 只读扩容 | v3_reads、compute_reads | test_v3_reads.py、test_compute_reads.py。读副本不能补同步名册 |
| P3 升配与迁移 | v3_resize、v3_relocate、v3_backup | test_v3_resize.py、test_v3_relocate.py。不得跨任期续写旧基线 |
| P4 标准安装及演进 | standard_install、v3_evolve、project_services | test_standard_install.py、test_v3_evolve.py、test_project_services.py。双节点换版条件未扩大 |
| P5 恢复及故障域 | v3_archive、v3_restore、storage_recovery.cjs | 见基线。物理异机、整站切流及异地 RPO/RTO 仍待独立验证 |

本轮没有删除任何入口。现场盘点须区分已安装、已启用和近期成功执行，不能凭仓库静态引用推断可卸载。
