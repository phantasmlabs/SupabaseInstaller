# 在无源站条件下恢复到隔离环境

> 历史记录。原生 HA 实验、离线迁移和区域恢复工具已退出主线，以下旧命令不适用于当前发行包。当前操作见 [V3 手册](k3s-v3.md)。

[区域恢复工具](../../scripts/ha-region.py)将单个已核验的[本地完整恢复点](local-recovery-points.md)、匹配平台的 Provisioner、按 ID 保存的 PostgreSQL 镜像打包。可同时加入 Manager 二进制及加密控制面快照，或用多次 `--image-id sha256:…` 加入其他已核验的本机镜像。恢复时无需连接旧 Manager、原 Docker 引擎或镜像仓库。

**恢复结果保持隔离**。数据库核验后停机，新卷和项目资产保留。Manager 目录只供核对和后续重建。不会启动应用或切换域名，不会验证旧地域已隔离。此路径不包含 HA 物理集群的动态数据、外部 S3 对象历史或指定时间 WAL 回放。

## 准备独立材料

- 两端使用相同 OS 与 CPU 架构。准备可信的本地 Python 3.10+、同版本恢复脚本及 Docker CLI。Docker 使用本机 `/var/run/docker.sock`，目标主机应为无业务的隔离环境。读取备份介质时对照独立渠道保存的脚本，勿使用介质附带的未经核验的脚本。
- 仓库、包目录和输出父目录均为当前用户持有的 0700 目录。输入文件不接受符号链接、硬链接、跨用户或组及其他用户可写文件。二进制由当前用户持有且可执行。所有路径均为绝对路径。恢复目录须为新路径，介质以外的私有工作区需能执行二进制、保留对象扩展属性，预留整包临时副本、Docker 镜像、独立数据库卷及项目提取空间。
- `database.key` 是独立的原备份密钥，64 位十六进制。另为 Manager 快照准备独立随机 32 字节的标准 Base64 密钥 `control.key`。两者存放在包外，均为 0400 或 0600。Manager 旧主密钥也须独立保管，不会写入包。
- 保持项目配置不变，先在 Manager 看到本机完整恢复点已通过核验，再生成同一修订的控制面快照。控制面快照包含整个 Manager 的项目目录、节点和已加密凭据，必须按全局权限保护。打包只检查快照帧格式，恢复时使用独立密钥认证并比对项目、修订、操作和完整备份清单。不要在打包命令行放置密钥内容。

## 源端导出

以下操作在可信运维终端完成。若数据库文件与备份仓库位于不同主机，先在 Manager 主机执行第一条备份命令，再通过受保护的渠道传输加密文件。按实际路径调整环境变量。备份期间使用的 Manager 与 Provisioner 应为同一版本。

```sh
umask 077
export MANAGER_DATABASE_PATH=/var/lib/supabase-manager/manager.db
/opt/sbi/manager backup-control-plane /srv/export/control.enc < /srv/keys/control.key

python3 -I -B scripts/ha-region.py pack \
  --repository /srv/backups --id "$BACKUP_ID" --key-file /srv/keys/database.key \
  --provisioner /opt/sbi/provisioner \
  --manager /opt/sbi/manager --manager-bundle /srv/export/control.enc \
  --target /mnt/offsite/region-001
```

不需要 Manager 快照时同时省略 `--manager` 和 `--manager-bundle`。内部调用 `export-backup` 从复制后的文件进行隔离验证。成功后在独立受信记录中保存输出的 `manifestSha256`、项目 ID、恢复点 ID 和修订，连同完整目录分别交付。包中不包含密钥和原仓库激活记录。确认输出介质确实是异地存储，未完成的包不能使用。

生成控制面快照时，Manager 在本机临时目录创建 SQLite 明文副本。将 `TMPDIR` 设在受保护的本地卷上，预留至少一个完整数据库的空间。正常退出会清理临时副本，异常中断后需检查残留的 `.manager-snapshot-*` 目录。异地输出目录只接收加密包。

## 新地域离线还原

`PIN` 必须来自此前独立保存的记录，不能从收到的文件自行计算后直接信任。以下三个操作独立执行。每次均复核外部固定摘要、分域 HMAC、完整文件集合与各文件 SHA-256。仅在全部通过后从本机私有副本执行恢复程序。

```sh
umask 077
kit=/mnt/offsite/region-001
key=/srv/keys/database.key
python3 -I -B scripts/ha-region.py verify \
  --bundle "$kit" --manifest-sha256 "$PIN" --key-file "$key"
python3 -I -B scripts/ha-region.py restore-manager \
  --bundle "$kit" --manifest-sha256 "$PIN" --key-file "$key" \
  --control-key-file /srv/keys/control.key --target /srv/rebuilt/control
python3 -I -B scripts/ha-region.py restore \
  --bundle "$kit" --manifest-sha256 "$PIN" --key-file "$key" \
  --target /srv/rebuilt/project
```

包含控制面快照时，也可以用以下命令替代上面的两次还原。两个目标必须是各自独立的新目录。先验证并隔离 Manager，核对备份记录后才导入镜像、还原项目。后半程失败时保留隔离目录和已导入的镜像，排查后使用新的目标路径重试。

```sh
python3 -I -B scripts/ha-region.py restore-all \
  --bundle "$kit" --manifest-sha256 "$PIN" --key-file "$key" \
  --control-key-file /srv/keys/control.key \
  --control-target /srv/rebuilt/control --target /srv/rebuilt/project
```

- `verify` 不调用 Docker 或包内程序。介质完整性通过后仍需执行实际的离线还原。
- `restore-manager` 无需 Docker。成功输出 `manager-isolated`，目录保留 `manager.db` 和 `inventory.json`。项目修订或备份清单不匹配会失败，已解出的隔离目录应保留排查，不要作为在线数据库启用。未打包 Manager 时跳过此步。
- `restore` 用 `docker image load` 导入并逐项核对镜像 ID，随后调用 [restore-point](isolated-recovery.md)。成功回执须显示 `stopped`，项目身份检查通过。镜像导入后即使恢复失败也可能留在目标 Docker 上。保留恢复目录和签名回执，禁止直接运行提取产物中的 Compose。
- 恢复后继续阻断业务入口和源站写入。域名交接、旧站回归保护、外部服务凭据及真实 RPO/RTO 需分别核对。上面的步骤没有执行生产激活。

## 本地回归

```sh
go build -o /tmp/sbi-region-manager ./apps/manager/cmd/manager
REGION_MANAGER_BIN=/tmp/sbi-region-manager python3 -I -B scripts/test-ha-region.py
```

测试在临时目录使用真实 Manager 二进制备份 SQLite，移除源文件后还原并核对隔离状态。Docker 和 Provisioner 由本地替身提供，覆盖载入顺序、摘要和镜像身份不符、错误密钥、符号链接及覆盖保护。

## 一并恢复项目密钥和入口配置

在关闭配置变更的同一个窗口内，按[项目资产导出步骤](local-recovery-points.md#加密补充项目密钥tls-和入口配置)生成独立加密文件。在上面的 `pack` 命令中保留 Manager 参数并追加 `--project-assets /srv/export/bee-assets.enc`。回执字段 `projectAssets` 表示包中包含该密文。恢复时在 `restore-all` 命令中追加 `--assets-key-file /srv/keys/bee-assets.key`。该密钥、控制面恢复密钥和数据库备份密钥须各自独立保管。

恢复时先验证密文和项目证据，再比对 Manager 快照。远端项目按原节点 ID、项目 ID 和公开 slug 复算实际 Compose 名称。项目材料提取到控制面目标下的 `project-assets/`，包含明文私钥，目录需保持私有。单独的 `restore-manager` 不会提取这些文件。失败后保留隔离并改用新目标，禁止将旧的入口配置直接加载到线上 Nginx。

## 隔离启动应用

使用 [ha-isolated-apps.py](../../scripts/ha-isolated-apps.py) 在**可丢弃的恢复副本**上验证应用启动。仅支持本机 Docker、Compose v2 和已还原且停机的 `scope=local` 完整恢复点。工具不执行归档中的 Compose。预先在可信环境编写专用发布 JSON，权限为 0600，独立记录文件 SHA-256。顶层填写 `projectId`、`backupId`、整数 `revision` 和 `services`。服务映射至少有 `rest` 和 `gateway`，可增加 `auth`、`functions`、`storage`、`realtime` 和 `supavisor`。

每项服务填写本机已有的完整 `sha256:…` 镜像 ID 作为 `image`，以及字符串映射 `environment` 和仅含 `test` 命令数组的 `healthcheck`。可提供字符串数组 `command`、`entrypoint` 和字符串 `user`。在发布文件中禁用邮件、Webhook、外部任务和遥测。使用恢复实例的数据库凭据和签名身份，在健康检查中按需执行登录、旧 JWT、RLS 或对象读取等业务检查。该文件含敏感材料，不得存入代码库。

所有服务共享恢复库的无外网网络命名空间，数据库只在其中监听 `127.0.0.1:5432`。服务间使用回环地址和互不冲突的端口，禁止指定宿主机端口、网络及额外挂载。Functions 和 Storage 分别只读挂载恢复的源码与本机对象至 `/home/deno/functions`、`/var/lib/storage`。Storage 要求 `STORAGE_BACKEND=file`。演练可能修改恢复库，严禁将其直接晋升为业务库。

```sh
python3 -I -B scripts/ha-isolated-apps.py \
  --provisioner /opt/sbi/provisioner --target "$TARGET" \
  --key-file /srv/keys/database.key --release /srv/drill/services.json --sha256 "$RELEASE_PIN"
```

成功时输出恢复 ID、服务清单、发布摘要和停止状态。健康检查失败时也会尝试关闭演练服务和数据库。异常中断时根据恢复 ID 检查专属 `sbi-drill-<ID>` 项目，确认没有残留容器并按[隔离数据库手册](isolated-recovery.md)停库。普通 `recovery-db --action start` 仍只使用 Unix 套接字。
