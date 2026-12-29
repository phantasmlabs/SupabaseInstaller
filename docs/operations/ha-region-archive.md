# 恢复地域的连续 WAL 归档与隔离回放

> 历史记录。原生 HA 实验、离线迁移和区域恢复工具已退出主线，以下旧命令不适用于当前发行包。当前操作见 [V3 手册](k3s-v3.md)。

在[三席位重建](ha-rebuild.md)之前，将重建 JSON 的 `archive` 设为布尔值 `true`，随后再固定配置摘要并登记见证和应用。默认关闭。存量运行中的配置已绑定到本次恢复身份，不能直接改文件或替换启动命令。新配置只适用于 PostgreSQL 17、64 位小端、16 MiB 段和 8 KiB WAL 页。

三个席位使用 `archive_mode=always`，因此备库也保留回放的完整段。每席在自身的持久卷 `/rebuild/wal-out` 提交已完成的段和时间线历史，使用临时文件、同步和不覆盖链接。设置 `archive_timeout=60s`。PostgreSQL 收到成功只表示本席已落盘，异地转存另行确认。计时器按 Docker context 读取三席，某席失联时仍处理其他席位。通过系统标识、镜像、容器标签和恢复批次检查的文件才进入仓库。文件名、内容和恢复身份受独立 HMAC-SHA256 保护，目的端同步并回读通过后才按摘要清除本席同一归档文件。不会删除 PostgreSQL 的 `pg_wal` 文件。

## 部署

1. 在[入口角色](ha-delivery.md#地域角色安装)上部署脚本和单元。准备可信 Docker contexts，独立挂载具备文件锁、原子重命名和目录同步能力的加密卷。归档文件包含**明文 WAL**，HMAC 不提供加密。另行保护密钥及配置，禁止把密钥放进仓库。首次初始化时以 root 准备空目录和独立密钥。

```sh
set -eu
umask 077
mountpoint -q /srv/region-wal
install -d -m 0700 /etc/supabase-ha-archive
mkdir -m 0700 /srv/region-wal/app-01
(set -C; openssl rand -hex 32 > /etc/supabase-ha-archive/app.key)
```

2. 在恢复目录已有 `.rebuild` 且重新核对启动回执后，按下例建立 `/etc/supabase-ha-archive/app.json`，权限 0600。binding 填该文件中的 64 位摘要，不能使用旧批次或配置文件摘要。projectId、systemId、prefix、contexts、image 与重建计划一致。每个批次单独建仓，脚本读取配置和密钥时要求绝对路径、文件属于执行账号、无链接且权限 0600。

```json
{
  "projectId": "app",
  "systemId": "7412345678901234567",
  "binding": "<.rebuild 的内容>",
  "image": "sha256:<重建镜像 ID>",
  "prefix": "pg-recovered",
  "contexts": {"A":"region-a","B":"region-b","C":"region-c"},
  "repository": "/srv/region-wal/app-01",
  "key": "/etc/supabase-ha-archive/app.key"
}
```

3. 初始化、手工收集一次，确认后启用定时器。已有仓库跳过 init，沿用原配置和密钥。

```sh
tool=/usr/local/lib/supabase-ha/ha-region-archive.py
cfg=/etc/supabase-ha-archive/app.json
python3 -I -B "$tool" init --config "$cfg"
python3 -I -B "$tool" collect --config "$cfg"
systemctl enable --now supabase-ha-archive@app.timer
journalctl -u supabase-ha-archive@app.service -n 20
```

每轮每席最多复制 64 个文件，结束约 15 秒后再次执行。观察 pending、archiverOK、各席状态和本地卷及仓库容量。degraded 返回退出码 2，表示存在未确认席位、当前主库数量不为一或归档器报告失败。切主时旧席停机也会告警，存活席位继续按新时间线采集。容量不足或转存失败时保留原数据，先恢复挂载、连接和空间，再检查冲突、故障席位和源日志。禁止手工清空积压目录或覆盖仓库中同名文件。无自动过期清理，尚未异地同步的数据和未完成段存在损失窗口。停用计时器不会关闭数据库归档，卷仍继续增长。

## 从基础备份验证时间线及目标 LSN

沿用[在线基础备份](ha-postgres-migration.md#ha-在线基础备份策略)，先确认备份中的项目、系统标识与恢复地域匹配，并在独立渠道保管其 manifestSHA256。采集端和验证端分离时，将仓库、基础备份、密钥分别受控交付，按原权限保存，并预载相同镜像。在具备本地 Docker 引擎的专用隔离主机上执行，确保 Docker 数据卷也使用加密存储。验证须有从基础备份结束至目标 LSN 的完整归档和目标时间线及祖先的历史文件。选择已完成归档并有后续记录的有效提交位置，目标需晚于基础备份结束和最近一次分叉。

```sh
python3 -I -B "$tool" verify --config "$cfg" \
  --base /encrypted/base/point-01 --base-sha256 "$BASE_MANIFEST_SHA256" \
  --timeline 2 --target-lsn 0/5A01CF0
```

脚本核对单时间线备份的 backup.json、backup_manifest、归档签名、段头和分叉链。分叉所在段从子时间线取完整文件，拒绝用旧主的 .partial 补缺。验证容器使用固定镜像、无网络、只读源挂载与匿名工作卷，先在副本执行 pg_verifybackup，再用受控配置恢复并等待暂停。只有数据库仍处于恢复、达到目标 LSN 且配置为指定时间线才输出 replay-verified。恢复等待窗口为 300 秒，超时或有缺口均不能据此认定可恢复。命令退出时删除验证容器及临时副本，不启动业务或切换流量。此检查仅覆盖数据库，不能证明同一时刻的对象、签名身份或应用一致。正式地域恢复仍应走[一致性恢复包](ha-region-cluster.md)流程。
