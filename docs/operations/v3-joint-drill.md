# V3 联合恢复定期演练

本页说明同集群演练。双节点项目可改用[独立 Docker 联合恢复演练](v3-docker-drill.md)，无需向生产集群增加节点。

仅在受信管理机按需启用。演练读取 [Manager 已登记的联合恢复点](v3-joint-recovery.md)，不创建新备份，不暂停源端写入，不做身份登记或流量切换。必须能连接原集群、在线写主、Storage 及 Manager。整套集群失联时先按[控制面灾备](v3-control-recovery.md)处理。单机 Compose、原生 HA 和未带业务证据的历史备份继续使用各自原有入口。

## 准备可复核的恢复点

联合备份的 references 必须指向经审批的只读 SQL 表达式，并以 references_sha256 固定文件原始字节。演练和备份使用同一份受信策略。查询须返回下列字段，可附加原有对象引用、租户授权及其他业务约束。查询结果会完整比较，禁止放入原始令牌。变更前保留旧策略和密钥，禁止给历史包补签或修改回执。

以下示例适用于小型订单表，假设 confirmed 是持久化的最后确认时间。实际项目应从受信交易流水取时间，按稳定主键顺序计算摘要。统一时区和表示，覆盖关键业务表与授权关系，大表使用经审计的分段汇总。不能用当前时间代替已确认事务，不能将示例直接用于不匹配的数据库。

```sql
json_build_object(
 'lastConfirmedAt',(SELECT to_char(max(confirmed) AT TIME ZONE 'UTC','YYYY-MM-DD"T"HH24:MI:SS.US"Z"') FROM public.invoices),
 'rows',(SELECT count(*) FROM public.invoices),
 'rowsSHA256',(SELECT encode(sha256(convert_to(jsonb_agg(to_jsonb(i) ORDER BY id)::text,'UTF8')),'hex') FROM public.invoices i),
 'sessions',(SELECT count(*) FROM auth.sessions),
 'sessionsSHA256',(SELECT encode(sha256(convert_to(coalesce(jsonb_agg(to_jsonb(s) ORDER BY id)::text,'[]'),'UTF8')),'hex') FROM auth.sessions s))
```

选取最新已封存且已登记的联合点。缺失业务证据、密钥或回执冲突、写主或副本不符、对象版本损坏均停止，不回退到其他点。恢复使用独立非投票节点、随机临时命名空间、拒绝出入站的 NetworkPolicy、只挂载 sodium 的临时 Secret 和只读暂停的 PostgreSQL。数据库只监听容器内 Unix socket。必须在有 NetworkPolicy 执行能力的集群中启用并限制外部账号访问临时命名空间。原项目 Secret UID、签名标记与系统号仍按原账本验证。核对业务查询、Storage 版本和分块读回、函数文件、Manager 隔离标记与会话清空、加密凭据可用性。不会启动业务函数、重放生产登录令牌或访问用户回调。

## 调度

使用专用的 0600 配置 /etc/sbi/drills/shop.json。所有路径及执行账号遵照联合恢复策略。profile 指向已核准的配置，restore 固定恢复节点及 UID。定时任务使用单独预建的空版本桶列表，每次从前往后保留一个，一经预留即使失败也不复用。桶不得与其他任务共用，权限限于对应的隔离桶。保留对象及版本用于复核，按独立生命周期策略管理，提前补充桶池。

```json
{
  "state": "/var/lib/sbi/v3/shop",
  "repo": "/srv/sbi-backups/shop",
  "kubeconfig": "/etc/sbi/drills/shop.kubeconfig",
  "profile": "/etc/sbi/manager/joint.json",
  "destinations": ["sbi-restore-0123456789abcdef", "sbi-restore-abcdef0123456789"],
  "limits": {"rpoSeconds": 300, "rtoSeconds": 3600}
}
```

先手动运行一次。按部署目录调整 systemd 的挂载和写路径，必要时仅为在线 SQLite 的 WAL 共享内存目录增加写权限。服务身份必须可读原项目、创建专用命名空间及其中的网络策略、Secret 和临时 Pod，并有按 UID 清理的权限。不要给 Web 进程授予这些权限。

```bash
python3 -IB /opt/sbi/scripts/k3s/v3.py drill --config /etc/sbi/drills/shop.json
install -m 0644 /opt/sbi/scripts/k3s/sbi-drill@.service /opt/sbi/scripts/k3s/sbi-drill@.timer /etc/systemd/system/
systemctl daemon-reload
systemctl enable --now sbi-drill@shop.timer
systemctl list-timers sbi-drill@shop.timer
```

默认每周日 UTC 03:00 起随机延后至多 15 分钟。避开备份、升级与迁移窗口。监控失败单元及报告新鲜度。停用可执行 `systemctl disable --now sbi-drill@shop.timer`，保留报告和原联合恢复点。

## 读取结果

`repo/drills/<操作 ID>/report.json` 私有保存。只认可 VERIFIED。退出 0 表示通过且达标，2 表示验证通过但超出目标，1 表示失败。RUNNING 残留会阻断下一次任务，须核对操作 ID、命名空间、Pod UID 和隔离目录后人工处理，禁止批量删除或改成成功。故障时查看 phase，现场冲突时不要冒认替换资源。

- simulatedFailureAt 是原写主在身份核验后读取的 UTC 时间。target 是已验证恢复点。rpoSeconds 为两者之差。
- lastConfirmedAt 和 recoveredConfirmedAt 是线上与恢复副本最后确认的业务时间。transactionGapSeconds 是两者之差，不能据此推断丢失笔数。
- rtoSeconds 以单调时钟从演练启动、选择恢复点计至完整验证完成。durationSeconds 另含清理。失败不算达标。此计时不包括实际灾难发现、重建基础设施、DNS 切换或公网业务恢复。示例阈值是试点目标。

本机双节点验证入口为 `SBI_JOINT_MANAGER=/absolute/path/manager python3 -B scripts/k3s/v3_joint_smoke.py --drill`，需预装离线镜像和已核验的初始化 SQL。
