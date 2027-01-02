# 数据库身份迁移与恢复边界

升级前保留 Manager 数据库及加密密钥、项目配置、数据库卷、备份仓库和原始密钥。先升级提供相应接口的 Agent 或 Provisioner，再升级 Manager。不要把 JWT 明文补回 PostgreSQL。

| 部署 | 自动检查时机 | 首次写入依据 |
| --- | --- | --- |
| 本机与远程独立部署 | Manager 启动后扫描已应用、启用数据库的第一代部署 | Manager 加密凭据、已应用版本、运行配置、角色令牌、容器挂载及系统编号一致。远程还要求已登记安装、当前节点凭证和项目归属锁 |
| 原生 HA | 新种子初始化，或托管应用启动时检查所在成员 | 新种子仅允许空卷。已有主库必须有匹配的旧 JWT 设置，且 TLS、系统编号、Patroni 主库检查通过。备库只读核验 |
| K3s V3 单节点与 HA | Manager 创建物理备份或定时任务创建新基线时 | 集群与命名空间 UID、资源归属、不可变 Secret UID、写入节点、数据路径、系统编号及实际 sodium 文件。HA 按登记拓扑校验完整 TLS 同步流集合、节点身份、数据库系统号和 WAL 回放位置。双数据节点要求一条，三数据节点要求两条。见证不计入数据副本，缺流不能降级。见[实测记录](architecture-baseline.md) |

## 冲突处理

任一已存在的证据不符即停止操作。先核对部署目标、原始密钥、数据库卷与系统编号。不要删除回执、重置数据库设置或改写归档。独立部署的重试及日志见[本机恢复点](../operations/local-recovery-points.md#核对-jwt-身份)。远程恢复点在节点本地使用物理目录名离线恢复，Agent 不开放远程 restore-copy。远程请求只发给绑定的 Agent，由 Agent 在锁内把逻辑名称转换为该节点的物理目录名。节点不可达时不在 Manager 主机执行。

原生 HA 使用种子 ID、集群作用域、清单摘要及系统编号派生 `sbi.ha_jwt_v1`。新种子的配置卷保存 `.ha-jwt-v1` 供初始化重试核对，原有 `.ha-seed` 格式不变。只有备库承载应用时，旧库可凭匹配的旧设置通过只读核验，登记要等主库上的授权启动。无密钥的种子探测、停止席位的物理快照、跨区复制和复制账户执行的基础备份都不具备签名凭据写入权限。恢复后仍须完成目标端的身份核验，复制成功本身不能证明 JWT 归属。

K3s V3 使用 `sbi.v3_jwt_v1`。备份仓库的 `database-identity` 回执只保存范围、系统编号和版本。登记后凭据丢失会停止采集。旧归档保留，定时任务创建新基线，禁止把新 WAL 追加到未登记的基线。隔离恢复 Pod 只挂载 sodium 文件，在暂停回放、确认只读后从标准输入接收校验查询。旧归档必须有匹配的旧设置或绑定，新归档必须有绑定。两者共存时逐项核验。两者都没有的历史归档无法自动证明身份，应保留原件并从可信源库重新备份。

## 可复验入口

- 远程路由与真实容器使用 `TestRemoteProjectRouting` 和设置 `SBI_TEST_BACKUP_IMAGE` 的 `TestStartupIdentityDocker`。
- 原生 HA 使用[隔离联调](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-preflight.md)的 `TestLive` 及启用 `HA_APP_TEST=1 HA_SIGNING_ONLY=1` 的 `TestAllocatedBootstrapFixture`。
- K3s 使用 `scripts/k3s/v3_single_recovery_smoke.py` 与 `scripts/k3s/v3_recovery_smoke.py`。两者会启动临时特权容器，仅在隔离测试机上执行。
