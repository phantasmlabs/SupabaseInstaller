# P0-55 · 在 Standard HA 上接入 BGSGS 共享实例

仅限受信任的运维人员。配合 [P0-54 系统函数](system-edge.md)使用。预先核实安装 ID、数据库系统标识、数据库名、私网写入口和独立的变更审批。物理克隆可能沿用相同系统标识，仍需核对实际连接目标。不要把签名私钥、管理员连接或 kubectl 交给游戏 Agent。

## 数据面

BGSGS 使用专用的 game_services、bgsgs_install 和 bgsgs_* 角色，不能在同一数据库安装两套相同命名的服务。平台在所有可晋升节点提供 pg_cron、逻辑复制和足够的后台进程。确认 cron.database_name 指向目标库，extensions 下有 pgcrypto，已有 Auth、Storage 私有桶、Realtime 表及 RLS。先用隔离副本验证现有业务。脚本不会修改共享数据库参数、自动重启服务或安装扩展。

从受审构建取得 shared-036.psql、shared-clock.psql、shared-health.sql 和各自的独立可信 SHA-256。使用独立直连写库的 supabase_admin 会话。PSQL_SERVICE 为管理员预先核实的 libpq service，不要经事务池执行迁移。下面的示例默认事务回滚。预演仍会申请锁，须安排维护窗口。

```bash
set -euo pipefail
bgsgs_database() {
  python3 -B scripts/k3s/system_database.py "$@" --directory "$RELEASE_DIR" \
    --database "$DATABASE" --system-id "$SYSTEM_ID" --checksum "$EXPECTED_SHA256" |
    psql -X -qAt -v ON_ERROR_STOP=1 "service=$PSQL_SERVICE"
}
bgsgs_database migrate
```

先预演再经批准执行 `bgsgs_database migrate --apply`。无账本旧库仅接收经独立参考库验证的接管包，见 BGSGS 仓库 docs/shared-ha-55.md。刷新 PostgREST 并实测 RPC。关闭 LISTEN 的实例需由平台自行滚动刷新。为 bgsgs_edge 配置私网登录和独立凭据。确认没有尚在执行的旧调度。换用调度包摘要，依次执行 `bgsgs_database schedule --require-recovery` 和经批准的 `bgsgs_database schedule --require-recovery --apply`。未认领的同名任务会阻止安装，须人工核对后迁移，不要删除其他应用的任务。

## 应用面

1. 系统函数每个可回切版本的独立不可变 Secret 增加同一环境专属 BGSGS_CLOCK_TOKEN，使用 32 个以上随机字节的无填充 base64url，长度 43 至 128。只经平台密钥管理通道分发。保持两版令牌一致，轮换时同步调度器。禁止把令牌写进 SQL、容器参数、玩家包或普通函数。
2. 发布兼容的系统函数，先同步两个标准网关。公网精确拒绝 poll、reset、match，清除外部调度头。玩家、开发者和 Agent 原路径继续校验 apikey 和 Bearer。Stripe 和权威服仍使用各自的应用层鉴权。
3. 读取当前 Service 注解中的修订，再执行下方操作。两个时钟副本只获授权引用一个键，使用集群私网 ClusterIP 唤醒现役版本。集群网络须受信任并执行 NetworkPolicy。集群内此跳使用 HTTP，跨不可信网络需要平台先提供加密隧道或服务网格。不要将 ClusterIP 直接暴露。时钟无需数据库或外部管理凭据。

```sh
python3 -B scripts/k3s/system_clock.py --context "$CTX" --namespace "$NS" \
  --project "$PROJECT" --operation "$OP" --expected "$ACTIVE_REVISION"
```

4. 每次切换、回滚或密钥轮换后重新同步时钟，确认就绪后再回收旧 Secret。首次安装时先确认业务队列为空或已完成待执行副作用的核对。恢复演练禁用时钟及相关 pg_cron 任务，禁止自动重放历史发奖或外发。
5. 切换到健康脚本摘要，运行 `bgsgs_database health`。要求 writer 和 schemaMatches 为真，P0-60 调度包的 jobCount 为 14，invalidJobs 和 dead 为 0。检查 lastRuns、积压持续时间和失败趋势。就绪探针只说明近期请求成功，不能代替业务验证。遇到故障先保留队列再修复，勿直接回退共享数据库。

执行器只拼接经审批的包。不要接受用户上传的任意 SQL 或以同目录不受信任的散列作为信任来源。管理面仍是平台 CLI，未新增图形化发布入口。


## P0-60 分钟任务

调度和健康脚本必须配套更新。新版安装时使用 --require-recovery 在提交前验证三项分钟任务、每五秒的补偿器、任务归属、摘要与角色权限。预演也执行检查。保留旧版工具兼容路径仅供旧包使用。升级前确认旧调度已退出，新安装从下一个 UTC 分钟开始，不推断安装前历史。重装保留原有进度，检查首次执行。回退不能只换回旧 cron 命令，否则新旧调度器可能同时运行。先停相关调度，核对待执行分钟和已成功凭据，保留游标与凭据表。

检查 minuteRecovery.tracked 为 3，overdue 和 retrying 均为 0。lastRuns 中 failed 保留 25 小时原始失败，仅 server restarted 且相同任务和分钟有提交凭据时计入 proven。任一 failed 大于 proven 时阻断，禁止清空 cron 日志或手改游标。核对 bgsgs_install.minute_cursor 的 due、failures、last_error 与 retry_at。故障修复后由补偿器按顺序重试，对应 minute_receipts 保留七天。异地恢复时先隔离外发与调度，核对恢复点和历史积压再恢复时钟。仅覆盖三个数据库状态巡检任务，不对外部通知、付款或任意 Cloud Code 提供恰好一次保证。
