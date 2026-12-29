# 单机与 HA 之间迁移 Storage 对象

> 历史记录。原生 HA 实验、离线迁移和区域恢复工具已退出主线，以下旧命令不适用于当前发行包。当前操作见 [V3 手册](k3s-v3.md)。

[迁移工具](../../scripts/migrate-ha-storage.py)只复制当前 Storage 对象并核对数据库目录。支持本机文件租户到三席共用的 S3 租户，以及反方向到一个**全新的**本机目录。它不会修改源对象、启停数据库、替换运行配置、改 DNS 或恢复业务写入。`handed-off` 表示对象侧交接凭据已签发，仍需项目迁移流程核对数据库进度、签名身份、原域名和唯一写主。普通配置更新对非空本地 Storage 的保护继续生效。

## 准备

- 运行环境为 Linux，Python 3.10+、支持条件 PutObject 和 DeleteObject 的 boto3/botocore、psycopg2 2.9，以及支持 `user.supabase.*` 扩展属性的本地文件系统。S3 使用 HTTPS 和路径式访问，凭据由受控 AWS 配置提供，私有 CA 可设置 `AWS_CA_BUNDLE`。禁用不需要的云实例凭据自动发现。使用专用访问策略限定租户前缀，仅目标端需要写入和删除权限。
- 使用与项目后端相同的默认 [Storage v1.98.7 版本路径](https://raw.githubusercontent.com/supabase/storage/v1.98.7/src/storage/backend/adapter.ts)。本地根目录是 `volumes/storage/<GLOBAL_S3_BUCKET>/<STORAGE_TENANT_ID>`，旧部署的空桶前缀可以省略。根目录末段必须是原项目 ID。HA 端由工具加上服务器 ID 前缀。对象路径为桶名、对象名、可选版本号，以斜杠分隔。仅接受单对象至多 50 MiB、标准 MD5 ETag 和类型、缓存、编码等可映射属性。分段上传 ETag、额外用户属性、分隔符变体或目录链接会阻止交接。S3 旧版本和删除标记不在本次迁移范围。
- 分别设置两个 PostgreSQL 服务别名，使用私有 `pg_service.conf` 和 `pgpass` 文件，配置 `sslmode=verify-full` 及各自受信任的 CA。指向源写主及物理克隆后已独立隔离的目标可写实例。账号能查询 `pg_control_system()`、读取并锁定 `storage.buckets` 与 `storage.objects`。两个服务必须确实指向不同环境。系统标识一致只能证明数据库同源，不能证明数据追平。
- 目标必须为空并从预复制开始独占。不得让旧目标继续接收任何应用、后台或绕过 Storage 的直接写入。退回单机时，预先创建新的空租户目录，拥有者设为目标 Storage 运行用户。迁移期间禁止其他进程修改目标目录结构。为每个方向和尝试使用独立的 0700 工作目录，保护其中包含对象路径和校验值的 SQLite 记录。
- 在项目迁移清单中另外记录原域名、签名身份、最终 WAL 位置、迁移方向、两端服务解析结果与流量状态。不要把凭据放入配置、日志或 shell 参数。

示例配置 `/secure/storage-plan.json`。反向迁移时交换两端并替换本地路径和数据库服务，保留原始项目 ID。

```json
{
  "projectId": "source-project",
  "systemId": "7412345678901234567",
  "source": {
    "kind": "file",
    "root": "/srv/source/volumes/storage/stub/source-project",
    "service": "source-pg"
  },
  "target": {
    "kind": "s3",
    "tenant": "0123456789abcdef0123456789abcdef",
    "endpoint": "https://s3.example.internal",
    "region": "us-east-1",
    "bucket": "ha-objects",
    "service": "target-pg"
  }
}
```

## 复制、校验及中断恢复

在仓库根目录运行以下命令。命令中的两个确认开关只能在实际满足隔离和排空条件后使用。工具不会尝试自动操作外部负载均衡器或后台写入者。

```bash
install -d -m 0700 /secure/storage-run-01
migration=(python3 -I -B scripts/migrate-ha-storage.py)
plan=(--config /secure/storage-plan.json --state /secure/storage-run-01)
"${migration[@]}" precopy "${plan[@]}" --target-isolated
"${migration[@]}" status "${plan[@]}"
```

1. 源端可继续写。预复制可重复运行，先复核已写目标，计算对象 SHA-256，仅写新增或已改变的内容和属性。目标写入前记录意图，回读通过后才确认。丢失回执时用同一目录及原配置再次执行。源对象并发变化导致复制失败时可重试。目标出现未登记写入时拒绝继续，不清除陌生对象。
2. 停止源端上传、覆盖、删除、后台写和直接文件或 S3 写入，等待在途请求完成。保持目标禁止应用写入。执行以下命令。

```bash
"${migration[@]}" seal "${plan[@]}" --target-isolated --writers-drained
```

3. 工具对源元数据申请 SHARE 表锁，执行最后一轮增量同步，移除只在预复制期间写入、后来已从源端消失的目标对象。删除前需要已存摘要匹配。随后重新扫描双方，逐对象核对路径、版本、大小、ETag 和可映射属性。丢锁、额外对象、目录缺失或元数据漂移均不产生新交接凭据。锁在命令结束时释放，外部停写必须一直持续。锁等待为 5 秒，空闲事务超过 10 分钟时会被数据库中止。对于大量对象，需先充分预复制并规划扫描窗口。
4. 按[数据库隔离复制](ha-postgres-migration.md)完成 PostgreSQL 最终同步并隔离源站。目标库必须可加锁且仍禁止业务写入。核对数据库追平后执行下列命令。工具重新读取双方目录和对象，核对系统标识、所有桶与对象行、封存摘要和两端锁连续性。

```bash
"${migration[@]}" handoff "${plan[@]}" --target-isolated --writers-drained \
  --postgres-receipt /secure/clones/attempt-01/migration.json
```

5. 收到 `handed-off` 后保存 `plan` 和 `seal` 摘要，确认入口仍只有一个写入目标。响应丢失使用 `status` 查询。上层完成数据库及签名身份校验后才能切换服务。此工具不会实际切换业务流量。
6. 尚未签发交接凭据且目标始终隔离时可运行 `cancel`，需传入 `--target-isolated`。源数据和目标副本都会保留。已签发交接凭据后，即使切流状态不明，也禁止原批次直接取消、覆盖或回切。产生新写入后，从当前有效写主向另一侧新建空租户重新运行双向迁移，并同步或恢复数据库，禁止直接把域名指回陈旧副本。

## 本地测试

`python3 -I -B scripts/test-migrate-ha-storage.py` 使用临时目录、内存 S3 接口及模拟 PostgreSQL 目录，覆盖条件写、丢回执、增量新增、变更和删除、非空目标保护、锁失效、切流前取消、切流后禁止直接回退与反向同步。缺少 Linux 扩展属性接口的平台使用测试替身。未连接生产源站，也未执行多机验收。
