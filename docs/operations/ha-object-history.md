# S3 外部对象版本备份与隔离恢复

> 历史记录。原生 HA 实验、离线迁移和区域恢复工具已退出主线，以下旧命令不适用于当前发行包。当前操作见 [V3 手册](k3s-v3.md)。

[ha-object-history.py](../../scripts/ha-object-history.py) 读取 Storage 租户下的历史对象版本、覆盖记录和删除标记，按独立数据库备份形成加密归档。验证可以离线执行。恢复需要已还原的隔离 PostgreSQL 数据库和全新的目标租户，不开放流量，不执行生产回切。

## 适用范围

- 适用于已启用版本控制且支持 S3 ListObjectVersions、按 VersionId GET、PUT 和删除标记的专用后端。备份账户只读。恢复使用独立账户、不同名称的空隔离桶与相同的租户前缀。不得挂接生产应用，禁止其他写入，关闭自动清理和跨桶复制。不要给恢复账户访问源桶的权限。
- 仅保存仍由后端保留的版本。早于启用版本控制、已永久删除或生命周期清除的内容无法补取。脚本拒绝未启用版本、null 版本以及无法确定先后顺序的同时间删除与写入。无版本能力的后端不能承诺覆盖或删除历史。
- 沿用[对象迁移](ha-storage-migration.md)限制。每个版本最多 50 MiB，仅支持可验证的单段 MD5 ETag、Content-Type、Cache-Control、Content-Encoding。自定义元数据等不受支持。最多 10 万个历史项，原始清单上限 64 MiB。ACL、IAM、法律保留、生命周期及其他桶策略由管理员独立保管。目标生成新的原生版本号和时间戳，归档保留源 ID 和时间。重放按每个对象的原始顺序执行。
- 使用 Linux Python 3.10+、系统 /usr/bin/openssl、同目录 ha-region.py 和 migrate-ha-storage.py。采集与恢复另需 boto3、psycopg2，可通过发行版安装在 Python 隔离模式可见的系统目录。凭据使用受保护的 AWS 配置与 libpq 服务文件，数据库要求 verify-full TLS 和 Storage 目录锁权限。归档父目录使用 0700，配置、数据库清单和独立随机 64 位十六进制密钥文件使用 0600，均用绝对路径。密钥必须在仓库外独立保管。

## 采集

1. 在入口、后台任务、外部对象写凭据与直连数据库层阻止业务写入。在整个数据库和对象采集窗口保持停写。禁用可能清理旧版本的自动任务。--writers-drained 表示已经确认这些条件；工具不会代为修改 IAM。
2. 在同一窗口创建并核验[数据库备份](database-backups.md)。在可信端保存其 manifest.json 原始字节的 SHA-256，异地独立登记。此工具核对该摘要及项目、数据库系统、备份 ID。数据库签名及密文完整性由 Provisioner 的 verify-backup 核验。
3. 为源编写配置，service 指向源数据库。tenant 使用实际 32 位小写十六进制前缀。另建恢复配置，将 source 改为 target，改用隔离桶与恢复库服务。

```json
{
  "projectId": "project-id",
  "systemId": "7412345678901234567",
  "source": {
    "kind": "s3",
    "endpoint": "https://s3.example.internal",
    "region": "us-east-1",
    "bucket": "primary-objects",
    "tenant": "0123456789abcdef0123456789abcdef",
    "service": "source-pg"
  }
}
```

以下使用 Bash。先设置 BACKUP_ID 与独立保管的 DB_SHA256。archive 必须尚不存在。

```bash
history_tool=(python3 -I -B scripts/ha-object-history.py)
common=(--project-id project-id --backup-id "${BACKUP_ID:?}" --archive /srv/vault/history-01 --key-file /secure/history.key)
database=(--database-manifest "/srv/database/$BACKUP_ID/manifest.json" --database-sha256 "${DB_SHA256:?}")
"${history_tool[@]}" backup "${common[@]}" "${database[@]}" --config /secure/source.json --writers-drained
```

最初按版本 ID 读取各对象。随后在 PostgreSQL 目录锁内复查完整版本列表和当前对象元数据，锁过期即拒绝发布。每个对象及清单分开使用随机派生密钥和 OpenSSL AES-256-CTR 加密，独立 HMAC-SHA256 验证通过后才解密。将输出的 manifestSHA256 与数据库备份、归档密钥分开保管。

## 独立验证与恢复

将完整归档移到隔离端，保留文件权限。按隔离端路径重新定义上方数组。设置 HISTORY_SHA256 为独立获得的清单摘要。verify 无需对象或数据库连接。

```bash
"${history_tool[@]}" verify "${common[@]}" --manifest-sha256 "${HISTORY_SHA256:?}"
"${history_tool[@]}" restore "${common[@]}" "${database[@]}" --manifest-sha256 "$HISTORY_SHA256" \
  --config /secure/isolated.json --target-isolated
```

restore 先核验每个密文和明文摘要、目标历史为空及恢复数据库的完整 Storage 目录摘要。在目录锁保护下按顺序创建历史版本和删除标记，复查新版本列表、当前版本及逐版本内容。成功返回 phase=isolated 和源目标版本对应关系的摘要。失败时保持隔离，保留现场，另用新目标；禁止重放到已有历史的目标。不要把对象重放完成当作整站恢复许可。

本地运行 `python3 -I -B scripts/test-ha-object-history.py`。测试使用临时加密归档、模拟 S3 分页与目录锁，不涉及现场凭据和实机恢复。
