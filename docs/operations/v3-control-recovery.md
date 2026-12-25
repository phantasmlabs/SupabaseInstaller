# V3 内嵌 etcd 控制面灾备

在**独立可信 Linux 备份机**运行 `v3 control`。仅支持标准路径、K10 Server Token、自签名服务端 CA 和内嵌 etcd。单机 Compose、原生 HA 不依赖此流程。etcd 包含整个集群的 Secrets，须按集群最高权限保护。控制面快照不能恢复 PostgreSQL 卷、对象或 Manager 目录，仍需保留 1.2 联合恢复点。此入口不做数据库身份补登记、选主或切流。

## 首次登记

1. 在源机核对 K3s 服务配置、快照目录、可用空间和最近的 `k3s etcd-snapshot ls` 结果。检查本地快照周期、保留份数、是否配置远端上传及其目的地。程序只请求本地按需快照，保留现有计划。详见 [K3s 快照](https://docs.k3s.io/cli/etcd-snapshot)和 [Server Token](https://docs.k3s.io/cli/token)。
2. 在备份机安装同版脚本及 Manager，准备专用 SSH 身份，限备份机来源，禁用转发、PTY 和代理。该身份需可执行 root 命令，必须按生产管理员密钥保管。通过独立渠道核对 SSH 主机密钥并写入专用 known_hosts。源机应能从 /usr/local/bin、/usr/bin 或 /bin 执行 k3s 和 kubectl。不要启用自动接受新主机密钥。
3. 将可信 V3 状态目录的稳定副本单独加密保管，使用时挂入备份机。两个独立密钥分别用密码管理系统生成 32 个随机字节，标准 Base64 单行保存，独立托管，禁止放入备份仓库。所有输入使用绝对无链接路径，文件 0600，目录 0700，执行账号持有。暂存使用足够容纳两份快照的私有 tmpfs，禁用未加密交换。源机和备份机各留出快照空间。
4. 准备离线同架构、同版本的可信 rancher/k3s 镜像，用本地 image ID 固定。恢复会核对容器内 K3s 二进制与原件的 SHA-256。使用本机 Docker 引擎，禁止指向生产 Docker。

配置示例位于 `/etc/sbi/control/demo.json`。首次检查后才填入 pins。

```json
{
  "host": "root@control.example.internal",
  "knownHosts": "/etc/sbi/control/known_hosts",
  "identityFile": "/etc/sbi/control/pull.key",
  "state": "/etc/sbi/control/demo-state",
  "manager": "/opt/sbi/manager",
  "repo": "/srv/sbi-control/demo",
  "scratch": "/run/sbi-control-demo",
  "snapshotKey": "/etc/sbi/control/snapshot.key",
  "tokenKey": "/etc/sbi/control/token.key",
  "image": "sha256:<64 hex digits>",
  "retentionDays": 30,
  "minFreeBytes": 10737418240,
  "pins": {}
}
```

```bash
control() { /usr/bin/python3 -IB /opt/sbi/scripts/k3s/v3.py control "$@" --config /etc/sbi/control/demo.json; }
control inspect
```

检查只输出候选身份及摘要。与独立可信记录核对集群、命名空间、项目操作、不可变数据库 Secret、etcd 成员、节点、版本、二进制及完整 token 文件摘要（包括原换行）。确认后将整个结果写到 pins。禁止把实时输出自动用作可信基线。密钥轮换、成员或版本变化时停用旧任务，人工复核后用新仓库和独立配置登记，保留旧配置、账本、密钥和镜像以便恢复旧点。

## 备份与监控

```bash
install -d -m 0700 /run/sbi-control-demo /srv/sbi-control/demo
control backup
control status
```

先核对异机卷已挂载。每次检查可信账本与在线身份，在源端生成唯一快照，通过固定主机密钥的 SSH 拉取。快照和 Token 分别使用独立密钥和恢复点上下文加密。回读认证成功才原子发布，随后只移除本次已核对摘要的源端按需副本。中断后检查私有暂存区、源端 sbi- 前缀文件及已发布回执，不要批量删除。回执包含身份和摘要，仓库仍需访问控制。

可选在备份机安装 scripts/k3s 下的 sbi-control@.service 和 .timer 到 /etc/systemd/system，重载 systemd 后执行 `systemctl enable --now sbi-control@demo.timer`。默认 UTC 00:15 和 12:15 触发，最多随机延后十分钟。用 `systemctl list-timers sbi-control@demo.timer` 核对。定时服务管理 /run 临时目录，手动操作前先确保目录存在且无并发任务。

独立监控定期执行 status 并接入服务失败告警。回执冲突、无备份、超过 24 小时无新点或容量低于阈值返回非零。低容量阻止新备份。outsideWindow 列出超过保留窗口的候选项，默认不自动清理。先验证较新的独立副本并确认旧基线不再需要，再按组织保留策略处理。status 仅认证回执，完整载荷须执行 verify。

## 离线恢复演练

```bash
control verify --point "$POINT"
control restore --point "$POINT"
```

POINT 为备份成功返回的完整编号。离线环境仅需原配置、账本、密钥、仓库、Manager 与本地镜像，无需源 SSH 私钥或生产 kubeconfig。先验证回执、两份密文、解密后摘要与 Token 指纹。恢复只在新建的无网络容器内执行 cluster-reset，使用独立虚拟网卡，无宿主挂载或端口映射，关闭 agent、调度器和控制器，无法连接生产 S3、OAuth 或邮件服务。API 就绪后复验原身份，结束时移除演练容器和匿名卷。不会保留可对外服务的副本。

任一阶段失败立即停止，检查报错阶段和可信记录。不要替换基线或跳过校验。停用时执行 `systemctl disable --now sbi-control@demo.timer`，保留原计划和全部异机恢复点。本机不同容器验证不代表物理异地容灾时限达标。
