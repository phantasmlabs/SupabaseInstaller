# Backups 使用与验证

## 使用

在项目的 Backups 中设置每天执行的 UTC 时间、保留天数（1 到 3650）和目标，再保存。启用时如果当天计划时间已过会补跑一次。调度状态写入加密目录，每个 UTC 日最多自动尝试一次，失败请检查状态并手动重试。保留规则在下一次成功的手动或定时备份后执行。始终保留最新的一份、导入的旧备份、上传失败的备份及已经换过目标的异地备份。后两类需要人工核对。恢复产生的副本独立占用磁盘，不随备份清理。

新备份含 PostgreSQL 物理数据和所需 WAL。源库需允许物理复制，使用与源库兼容的 PostgreSQL 17 工具和扩展，不支持外部表空间。外部对象、函数、配置和数据库外的加密密钥需另行保存。单机原仓库的本地恢复点仍通过原有 Provisioner 恢复。

- Local 将加密备份保存在工作容器的 /vault。
- R2 需要账户 ID 和桶。S3 需要区域（例如 us-east-1）和桶。OSS 使用兼容 S3 的接口，区域填写 cn-hangzhou 这类短名。生产连接只走 HTTPS。为项目单独创建有读、写、删除和分段上传权限的访问密钥，限制在 `supabase-manager/<项目 ID>/` 前缀。保存策略只检查输入，实际连通性以创建和恢复结果为准。
- 密钥文件必须独立安全托管。丢失本机目录后，用原项目 ID、原 32 字节密钥和原存储目标重新部署。选择 Recover by cloud backup ID，填写对象名去掉 .sio 的部分。无需本地归档。桶版本控制和对象锁可能保留历史版本。

## 恢复与读取

Restore 和 Restore from cloud 会生成独立数据目录，校验归档、执行 pg_verifybackup、清除源库复制配置并关闭 TCP，启动 PostgreSQL 后执行 SQL 检查再停止。当前版本不切换在线数据库。恢复目录包含明文，仅授权宿主机管理员访问。示例从本地集群恢复副本读取库列表，将路径换成页面显示的目录。请勿直接将恢复目录用于在线实例。

```sh
docker exec -u postgres sbi-recovery-recovery-1 sh -ec '
  cd "$1"
  pg_ctl -D "$PWD" -l "$PWD/read.log" -w start
  trap "pg_ctl -D . -m fast -w stop" EXIT
  psql -X -h "$PWD" -U postgres -d postgres -c "SELECT datname FROM pg_database"
' sh /vault/restored-替换为页面显示的完整名称
```

需要导出单表时可在上面的隔离会话中使用 pg_dump，指定同一个套接字目录和数据库。原单机仓库生成的恢复记录在 Provisioner 的 /var/lib/supabase-recovered 下，由原有 recovery-db 工具管理。

## Docker 接入

每项目部署一份独立服务。用不同 Compose 项目名隔离数据卷。单机和集群共用 apps/recovery 和相同页面。没有挂载工作进程时保留原有备份页面。不要同时为同一项目启用两套调度。

1. 在 apps/recovery 下用 Go 1.27 执行 `CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o /受保护目录/recovery-worker .`。x86 主机改为 amd64。
2. 设置 RECOVERY_PROJECT 为项目 ID，RECOVERY_BINARY 为上一步文件的绝对路径，RECOVERY_KEY 为仅所有者可读的随机 32 字节文件路径，RECOVERY_PGPASS 为权限 0600 的 PostgreSQL 密码文件路径，格式为 `主机:5432:replication:复制角色:密码`。每个项目使用独立密钥，升级时不要重新生成。
3. RECOVERY_IMAGE 使用与源库匹配且有 gosu 的镜像，单机例如 supabase/postgres:17.6.1.136。RECOVERY_NETWORK 填数据库 Docker 网络，RECOVERY_HOST 填单机数据库服务名或集群主库路由，RECOVERY_USER 填复制角色。恢复检查用户默认 postgres，可设 RECOVERY_RESTORE_USER。
4. 单机新建空 Docker 卷并将名称分别设为 RECOVERY_OPS 和 RECOVERY_LEGACY。Manager 叠加 deploy/docker-compose.recovery-manager.yml 挂载前者。原有加密仓库使用 deploy/docker-compose.backups.yml 叠加启动 Provisioner。集群复用已有 ops 和历史备份卷，历史卷只读挂载。工作进程使用 postgres 的组 101 与 Manager 通信。
5. 从项目根目录执行 `docker compose -p sbi-recovery -f deploy/docker-compose.recovery.yml up -d`。不要给 worker 挂载 Docker socket。首次启用后创建备份并恢复，记录备份 ID 和副本位置。

## 本机验证

- 集群旧物理备份和新加密备份均恢复成功。浏览器中启用每日备份，自动补跑后恢复成功。源库未被替换。
- 独立 PostgreSQL 17 数据库执行定时备份到本地 MinIO。源库标记由 65127 改为 997 后，云端路径恢复的副本读到 65127，源库仍为 997。
- 本地 MinIO 测试验证共用加密、上传、读取和过期清理流程。三种配置都使用本地测试端点，未验证真实云端凭据、签名兼容性、计费和权限。
- 单机原仓库 Docker 集成测试 TestLocalPointDocker 和 TestPersistentPITRDocker 通过。时间点与 LSN 回放由原有工具测试，面板恢复使用基础快照。
