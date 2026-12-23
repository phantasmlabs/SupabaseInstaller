# HA Elastic 的 Storage 与数据库联合恢复

仅限平台受信任运维作业。输入含特权凭据或玩家数据，不向租户、Edge、MCP 或网页提供执行接口。审批文件摘要应来自独立可信记录。禁用 shell 回显，不将密钥或原始导出送入日志。

## 数据库

- 现有 V3 单时间线仓库继续通过 scripts/k3s/v3_restore.py 创建临时 Pod。保存创建时的 UID。使用 storage_export.export(call, record, meta, target, node, ref, uid, sql, approved_sha256) 取原始 JSON 字节。sql 为 BGSGS 的 render.mjs snapshot 输出，审批完整字节，不自动去除空白。导出前后核对集群、命名空间、Pod 所有者、UID、节点、启动参数和恢复点。查询还要求 PostgreSQL 处于暂停的只读恢复状态。处理完调用原 cleanup。V3 归档程序仍要求切主后生成新基备。
- 本机 Patroni 物理归档走独立的 storage_pitr.py。仅在断网、可销毁的同版镜像内执行，/data 为空，/backup 只读。输入 JSON 包含 point 和可信 sql。point 含 base（13 位）、manifest（backup_manifest 的 SHA-256）、system、timeline（十进制字符串）和 at（UTC，六位小数）。目录为 /backup/base-<base> 和 /backup/wal，后者须保留 timeline history。禁用网络监听、复制、归档、预加载和写入。只有真实回放到指定时间并暂停才导出。不要把运行中数据库或现有卷挂载到 /data。
- 上述两种归档格式不可互换。目标实例若有加密扩展，必须另行保管并验证原始密钥。未完成源数据、WAL、密钥及对象异地恢复验证前不对外承诺灾备指标。

## 对象

通过具备 @aws-sdk/client-s3 的 Storage 镜像运行 scripts/k3s/storage_recovery.cjs。仅从标准输入传 JSON，标准输出为结果 JSON。live 和 history 是不同域的 S3 配置，各含 endpoint（HTTPS）、region、forcePathStyle、credentials（accessKeyId、secretAccessKey，可含 sessionToken）。校验只需 history。生产禁用 lab 标志，按操作分别授予列版本、读版本、条件新增和读取桶版本状态权限。禁止生产作业删除版本。版本保留期必须覆盖基备、WAL 和整个恢复窗口，备份桶另配保留锁及独立密钥。

1. archive 的 document 包含上面的 point 字段及 bucket、tenant、vault、refs。refs 来自 BGSGS 的 storage-references.sql。以 BGSGS 私有桶路径和 Storage UUID 为物理键，逐版核对长度和 SHA-256，使用独立备份桶版本 ID。保存输出的完整回执和独立摘要。只支持当前 BGSGS 物理布局及不超过 1 MiB 的单块。
2. verify 读取回执指定的备份版本。stage 指定独立空版本桶 target，先校验全部来源，再条件新增并读回校验。恢复后的元数据和目标桶一起在隔离环境验证，禁止直接覆盖共享库。
3. repair 仅接受经审批且仍被当前数据库引用的子集，并指定 project 和 environment。使用 BGSGS render.mjs select 生成该子集。条件新增发生冲突时只接受已有内容完全一致。对象写入与 SQL 没有分布式事务，须停写、停 GC、停外部副作用，失败时保留挂起状态并复核后重试。
4. 归档作业与恢复作业分离。数据库时间点若有任一缺失版本、校验不匹配、元数据漂移或账本冲突，停止切流。保持原栈，禁止跳过损坏对象或重放结算。

本机联测覆盖 Patroni、HAProxy、两套 MinIO 与 Supabase Storage。V3 Pod 导出仅做模拟单测。未修改线上集群或现有调度。
