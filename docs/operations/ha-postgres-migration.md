# PostgreSQL 17 双向迁移的隔离副本

> 历史记录。原生 HA 实验、离线迁移和区域恢复工具已退出主线，以下旧命令不适用于当前发行包。在线基础备份仍由项目 Worker 使用。当前操作见 [V3 手册](k3s-v3.md)。

[复制脚本](../../scripts/migrate-ha-postgres.py)支持单机升集群 `to-cluster` 与集群退回单机 `to-standalone`，两者均从当前有效写主采集一份新的物理全量副本。使用 PostgreSQL 17 原生 [pg_basebackup](https://www.postgresql.org/docs/17/app-pgbasebackup.html) 的 WAL 流与 [pg_verifybackup](https://www.postgresql.org/docs/17/app-pgverifybackup.html) 校验。脚本不会启动数据库、创建复制拓扑、接管业务写入或切换 DNS。输出不可直接用作运行目录。

## 准备与隔离

1. 业务方在迁移前留存稳定域名、签名身份、系统标识、恢复点和最终 WAL 边界。在服务端确认当前写主后，独立暂停应用、后台作业和直接数据库写入。整个复制和交接窗口必须保持停写，且不得发生写主切换。源或目标写入状态不确定时保留隔离并重新评估。系统标识不能区分同源备库与写主。
2. 目标使用独立的 Linux 环境、网络、空目录和 PostgreSQL 17 工具目录。执行用户需读取受控源凭据文件并拥有输出目录的父目录，权限 0700。为两个归档和解包后的数据库预留空间。暂不支持外部表空间、链接、压缩归档及不同 PostgreSQL 主版本之间迁移。目标需与源平台、数据库镜像、扩展及排序规则兼容。
3. 数据目录之外的 `pg_config` 卷、pgsodium 根密钥、证书、业务签名密钥、Functions 与 Storage 必须单独交接和校验。重新配置目标的数据库参数、访问规则、归档、Patroni、复制和 Agent 身份，防止带入旧主连接配置。源与目标的数据库连接凭据各自保管，不在脚本参数、回执或日志中传输。
4. 为源数据库准备单独的 libpq 服务配置和 passfile，路径为绝对路径，所有者为执行用户，权限 0600。只指定一个源地址和一个只用于复制的登录角色，需要两条复制连接和足够的复制槽。此地址应是受控的复制端点，证书应与 `host` 匹配，不能填负载均衡器或连接池地址。不得为迁移临时绕过 TLS。配置文件采用如下格式。

```ini
[migration-source]
host=pg-a
hostaddr=10.42.0.11
port=5432
user=ha_repl
sslmode=verify-full
sslrootcert=/secure/pg-ca.crt
passfile=/secure/source.pgpass
```

## 执行与交接

使用本地 Storage 的迁移先执行[对象预复制和 seal](ha-storage-migration.md)，在相同项目、方向和数据库系统标识下引用已封存状态目录。`--storage-state` 仅在未涉及 Storage 时省略。数据库工具通过独占该目录的锁防止复制期间再次封存或取消迁移。锁只保护工具间的状态，不能阻止业务写入。

```sh
python3 -I -B scripts/migrate-ha-postgres.py \
  --direction to-cluster --project-id source-project --system-id 7412345678901234567 \
  --storage-state /secure/storage-run-01 \
  --service-file /secure/source.conf --service migration-source \
  --bin-dir /usr/lib/postgresql/17/bin --output /secure/clones/attempt-01 \
  --writers-drained --target-isolated
```

脚本要求上层已经完成两个确认项。不会自行暂停写入，也不会修改任何源库配置。目标 `attempt-01` 必须尚不存在。先接收 `base.tar`、`pg_wal.tar` 和校验清单，只接纳普通文件和目录。检查 `PG_VERSION`、`backup_label`、`pg_controldata` 系统标识及全量校验结果。通过后写入 `pgdata/` 和 `migration.json`。回执含方向、项目、系统标识、服务配置摘要和数据库清单摘要，并在传入对象状态时绑定对应的封存摘要。中断后不允许覆盖同一目录，缺少完整回执的目录应继续隔离。排查后另选新目录重试。

在独立环境完成目标配置、外部密钥恢复和受控启动后，复核时间线、恢复进度、数据库身份、业务记录及唯一写主条件。目标服务仍不得对外接收写入。对涉及 Storage 的迁移，调用对象脚本 `handoff` 时传入 `--postgres-receipt /secure/clones/attempt-01/migration.json`。若两端目录差异或封存状态不符，保持隔离，重新同步对象并取得新的数据库副本。迁移完成后如果有新写入，禁止直接启用陈旧的源库，应从当前有效写主重新采集、同步或恢复。

本地执行 `python3 -I -B scripts/test-migrate-ha-postgres.py`。测试使用临时 SQLite、真实 tar 文件和模拟 PostgreSQL 工具，覆盖两种方向、拒绝覆盖、系统标识不符、危险归档、清单核验失败、封存状态绑定与停写条件。真实客户端、数据库和多机交接单独验收。

## HA 在线基础备份策略

在独立 Linux 备份机上按项目启用 [systemd 服务](../../deploy/systemd/supabase-ha-backup@.service)和[定时器](../../deploy/systemd/supabase-ha-backup@.timer)。默认关闭，启用后每天 UTC 02:00 起随机延迟最多 15 分钟，补跑错过的计划。只调用在线物理基础备份，不停写，不准备迁移回执。保护范围为 PostgreSQL 17 及该次备份需要的 WAL。另行保管 pgsodium、签名材料和运行配置。涉及 S3 的一致性恢复使用[区域恢复包](ha-region-cluster.md)。

准备专用无登录账号及同名组 `supabase-backup`。挂载有容量监控的独立加密卷到 `/srv/supabase-ha-backups`。备份为明文，必须限制卷访问。以下以项目 `app` 为例，先用受信清单核对系统标识并替换示例数值。首次安装时以 root 运行，切勿覆盖现有仓库标记。

```sh
set -eu
install -d -m 0755 /usr/local/lib/supabase-ha
install -m 0644 scripts/migrate-ha-postgres.py /usr/local/lib/supabase-ha/
install -m 0644 deploy/systemd/supabase-ha-backup@.* /etc/systemd/system/
install -d -o root -g supabase-backup -m 0750 /etc/supabase-ha-backup/app
install -m 0600 -o supabase-backup -g supabase-backup /secure/pg_service.conf /etc/supabase-ha-backup/app/
printf 'SYSTEM_ID=%s\n' 7412345678901234567 > /etc/supabase-ha-backup/app/identity
mountpoint -q /srv/supabase-ha-backups
mkdir -m 0700 /srv/supabase-ha-backups/app
printf '%s\n' app/7412345678901234567 > /srv/supabase-ha-backups/app/.ha-repository
chmod 0600 /srv/supabase-ha-backups/app/.ha-repository
chown supabase-backup:supabase-backup /srv/supabase-ha-backups/app/.ha-repository /srv/supabase-ha-backups/app
systemctl daemon-reload
systemctl start supabase-ha-backup@app.service
systemctl enable --now supabase-ha-backup@app.timer
```

配置使用上文格式，将服务名改成 `[source]`，确保专用账号可读取 CA、独占 0600 passfile。切主后先核对当前写主，再更新固定复制地址。数据库系统标识相同不能证明对端仍是写主。使用 `systemctl edit supabase-ha-backup@app.timer` 修改频率，在 `[Timer]` 下先写空的 `OnCalendar=` 再填写新值，重新启动定时器。停用执行 `systemctl disable --now supabase-ha-backup@app.timer`，已运行的备份继续完成。

同一仓库通过目录锁串行写入。仅采信含 `backup.json` 且状态为 `database-backup` 的独立目录，保存回执及清单摘要到独立渠道。使用 `journalctl -u supabase-ha-backup@app.service` 检查执行结果。失败目录不自动复用，历史备份不自动删除。恢复前在隔离副本上核对回执、系统标识和清单摘要，并重新执行 `pg_verifybackup`。这条路径不提供连续 WAL 归档或按时间恢复。
