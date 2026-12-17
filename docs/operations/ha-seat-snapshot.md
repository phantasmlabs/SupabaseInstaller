# 备份已停服的 HA 席位并在隔离目录还原

用于非空工作区和原始受管 Docker 本地卷退役前的保全。每份快照包含该席位的工作区与 etcd 成员数据、PostgreSQL 17 数据和配对的自定义配置卷。三席各用一份。在线业务继续使用[在线基础备份](ha-postgres-migration.md#ha-在线基础备份策略)，需要跨地域重新接管时另行准备[地域恢复包](ha-region-cluster.md)。

## 冻结并导出计划

先停止后台任务，进入维护，完整停服并执行 **Remove HA runtime**。保持维护，暂勿提交数据删除。确认 Agent 所在主机没有其他管理员或作业操作这些卷，部署机有足够的私有空间。Manager 需运行集群模式，以下命令使用其正常环境。每个文件使用新的名字，并分别传给对应的主机。

```sh
umask 077
set -euC
for seat in A B C
do
  ./manager plan-ha-seat-backup "$SERVER" "$HOLD" "$RUN" "$seat" > "seat-$seat.json"
done
```

计划只包含只读检查所需的身份、拓扑与配置摘要。命令核对维护令牌、已停止的运行代次、工作区、原始初始化记录、证书移除状态，已开始删除时拒绝生成。保留原始文件供恢复时使用。

## 在各席位分别采集

在原生 Linux Docker 主机上，使用与运行时 Agent 相同的系统账号、项目根目录 `NODE_PROJECT_ROOT` 和初始 PostgreSQL 镜像 ID `NODE_HA_SEED_IMAGE`，格式为 `sha256:` 加 64 位小写十六进制。需有权访问本机 Docker、原始卷挂载路径及工作区，安装 `/usr/lib/postgresql/17/bin/pg_controldata`。准备独立保管的 `DATABASE_BACKUP_KEY_FILE`，文件权限 `0400` 或 `0600`，内容为 32 字节随机密钥的 64 位十六进制文本。以下以 A 席为例。

```sh
./provisioner backup-ha-seat /srv/export/seat-A.enc < seat-A.json
```

在 Agent 工作区锁内复核停服记录、工作目录身份、etcd 数据和卷标签。要求两个原始本地卷都无挂载、数据库正常停库且系统标识一致。存在替代席交接记录、符号链接、硬链接或非普通文件时拒绝采集。命令不启停服务，不提交删除授权。保存成功回执中的 `sha256`，通过独立可信渠道交付摘要与计划。密文和密钥分开保管。

## 隔离还原

在隔离主机上准备同版本二进制、PG17 工具和密钥文件，不设置 `PROJECT_ROOT`、`NODE_PROJECT_ROOT`、`PROVISIONER_MODE`。输出目录必须不存在。父目录、密钥与密文路径全部使用绝对路径，禁止通过符号链接重定向。

```sh
./provisioner restore-ha-seat /srv/import/seat-A.enc "$PIN" \
  /srv/isolated/seat-A < seat-A.json
```

工具验证密文摘要、加密帧、绑定的计划及数据库停库身份，全部通过才发布 `workspace/`、`data/` 和 `config/`。目录为 `0700`，文件为 `0600`，归还原有运行账号所有权和启用服务须另行规划。私有目录含数据库密钥和原有拓扑，不可直接覆盖生产卷、复用 etcd 成员身份或直接接入原网络。中断后检查私有暂存目录 `.restore-seat-*`。在确认三份独立副本可用后，才按[退役手册](ha-preflight.md#永久删除已停服的集群数据)另行授权删除原数据。
