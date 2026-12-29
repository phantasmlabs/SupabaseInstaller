# 保留复制通道的双向迁移授权

> 历史记录。原生 HA 实验、离线迁移和区域恢复工具已退出主线，以下旧命令不适用于当前发行包。当前操作见 [V3 手册](k3s-v3.md)。

[ha-migration-guard.py](../../scripts/ha-migration-guard.py) 随 [site 角色](ha-delivery.md#地域角色安装)安装，供[专用 Nginx 入口](ha-site.md)在 `to-cluster` 和 `to-standalone` 中使用。由独立于源和目标的唯一 Linux 管理端运行。地域灾难恢复使用[独立授权机](ha-guard.md)。

## 适用前提

- 所有业务写入必须经过管理端控制的专用 systemd 网关，包括数据库连接、对象写入、异步作业及远端应用。业务不能直接持有绕行数据库、对象存储的权限或预签名直写地址。任一绕行通道、独立定时写入、第二管理端或不能同步停写的系统存在时，禁止使用此方案。该工具不会修改云 IAM 或终止源主机。
- 预先安装可持久 mask 的 vendor 单元。网关必须在退出前完成排空，停机后没有残留工作进程。源网关初始 enabled、active，目标网关 masked、inactive。将入口写服务与网关分开登记。单独的 replicationUnit 保持可用，仅允许物理复制、只读检查和 Storage 目录锁所需权限。守卫会核对源库无其他客户端和残留两阶段事务。持续存在的监控连接也会阻止停写确认。
- 提供站点专用部署单元 deployUnit，初始停止且不自启。配置为幂等、停止后不再服务、健康时持续 active。首次启动时从下文的项目状态读取 phase=starting、attempt、clone、seal 和 manifest。在独立工作目录**复制**已校验的 clone，按目标拓扑安装数据库、密钥和隔离应用，保留主库数据目录的原始 backup_manifest。禁止直接启动原副本，禁止自动打开业务网关。部署超时仍保留隔离，可重试 stage。具体镜像、卷、认证和节点编排由该单元负责。
- 管理端安装 PostgreSQL 17 客户端。只读 libpq 服务文件中登记 source、target 两个直达主库的 TLS 服务，指定独立主机名、地址、根证书和 passfile。核准连接到不同实例。检查角色须能读取 pg_control_system() 和会话、复制统计，目标还需读取数据目录内 backup_manifest 的字节以计算摘要。严格限制凭据和文件读取权限，禁止业务用户复用。目标私网 HTTPS 健康检查须覆盖实际数据库与对象访问，使用受信证书，检查接口仅允许管理端访问。
- 迁移切换命令、适配器与守卫在同一管理端以 root 运行，使用同一受保护的本地状态盘。源与目标必须由网络和凭据机制阻止其他控制端接管。

## 登记

创建 root 独占的 0700 目录 `/etc/supabase-ha-migration` 和 `/var/lib/supabase-ha-migration`。以计划规范 JSON 的 SHA-256 命名配置文件 `/etc/supabase-ha-migration/<plan>.json`，权限 0600。示例如下。

```json
{
  "planFile": "/secure/plan.json",
  "cutover": "/secure/cutover-01",
  "previousAttempt": null,
  "replicationSHA256": "<plan.serviceFile 原始文件 SHA-256>",
  "storageSHA256": "<对象迁移计划规范 JSON SHA-256>",
  "pgServices": "/secure/inspect.conf",
  "pgServicesSHA256": "<inspect.conf 原始文件 SHA-256>",
  "gateways": {
    "source": ["supabase-old-write.service"],
    "target": ["supabase-new-write.service"]
  },
  "replicationUnit": "supabase-copy.service",
  "deployUnit": "supabase-target-clone.service",
  "targetOrigin": "https://target.internal.example.org",
  "healthPath": "/health",
  "signingFile": "/secure/target/signing.material",
  "pgsodiumFile": "/secure/target/pgsodium_root.key"
}
```

cutover 必须与切换命令的 --state 一致。仅未使用 Storage 时将 storageSHA256 设为 null。pgServices 和独立凭据使用 0600。两份目标密钥必须与部署实际使用的字节一致。规范 JSON 使用 Python 的 `json.dumps(obj, sort_keys=True, separators=(",", ":")).encode()`。在 site.json 中将 guard 设为 `/usr/local/lib/supabase-ha/ha-migration-guard.py`，guardSHA256 设为已核准的脚本摘要。同步核验同目录的 ha-site.py 与发布清单。

## 切换与重试

按[切换流程](ha-cutover.md#运行与恢复)执行。授权状态保存在 `/var/lib/supabase-ha-migration/<projectId>.json`。每次操作独占状态目录，绑定计划、配置、尝试编号与随机隔离代次，拒绝重复挑战。源停写后持续复核复制服务和会话。升集群要求主库和两台不同地址的从库已回放至检查时的 WAL 刷盘位置。退单机检查目标主库和副本状态。启动及激活都会校验目标系统标识、清单、密钥和实际健康探针。启用目标网关前还会核对对象交接日志与数据库回执。

切换意图落盘后仅可继续向前恢复。切换前取消会屏蔽目标、停止本次部署、恢复源网关。每次重新迁移应核准当前拓扑，以原状态中的 active 或 aborted 尝试编号填写 previousAttempt，使用全新切换目录、部署单元与入口控制目录。禁止删除状态文件、恢复旧授权快照或手工解除源网关屏蔽。

本地 `python3 -I -B scripts/test-ha-migration-guard.py` 使用模拟服务及真实临时日志，未验证现场网络、systemd 单元和数据库权限。
