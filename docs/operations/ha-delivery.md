# 双模式安装与恢复交付说明

> 历史记录。原生 HA 实验、离线迁移和区域恢复工具已退出主线，以下旧命令不适用于当前发行包。当前操作见 [V3 手册](k3s-v3.md)。

## 安装和升级

当前公开安装默认单机。集群模式可创建私有集群，生产发布仍受限。使用同一版本的 Manager、Agent、脚本、单元模板和镜像。先执行 `scripts/install-supabase-manager.sh --help` 核对参数。

| 场景 | 操作 | 边界 |
| --- | --- | --- |
| 新单机 | `sudo ./scripts/install-supabase-manager.sh --mode standalone` | 沿用 New project。本机备份需另设 `--backup-root` 和 `--backup-key-file` |
| 旧版升级 | 先备份 Manager 数据库、主密钥、项目、配置及证书。保存原版本，再从新版本重跑安装脚本，省略模式 | 保留已有模式，旧版缺省为单机。数据库迁移后需要回退时使用原版本和升级前一致快照，先隔离新写入 |
| 管理端启用集群 | 新装用 `--mode cluster`。切换已保存模式先复核现有设置，明确指定 `--mode cluster --force` | 修改管理模式不会迁移已有项目。切回前先处置所有集群及定时器，不能靠改变模式撤销已启动的服务 |
| 新私有集群 | 接入三个独立故障域的[运行时节点](managed-nodes.md)，通过[预检和私有创建](ha-preflight.md#创建或续建私有集群) | `--ha-app-services auth,storage,supavisor` 按需选择。Storage 同时设置 `--ha-storage-s3-endpoint`、`--ha-storage-s3-bucket`、`--ha-storage-s3-region`。凭据仅配置在 Agent |
| 无人值守安装 | 加 `--non-interactive`，提供 `--public-origin`、`--certificate-file`、`--certificate-key-file` 和 `--project-root` | 证书与域名匹配，私钥放在受限文件中，保留已有密钥 |

## 管理 HA 在线备份策略

1. 在集群 Manager 打开 **Backups → Cluster backup policy**，选择已运行的私有集群，核对 Server ID 与数据库系统标识。启用每日备份并设置 UTC 时间，保存并下载策略。策略只含标识、修订号和定时器配置。维护期间、切换中或身份不匹配时暂停配置。遇到并发冲突先重新加载。
2. 在独立 Linux 备份机按[在线备份说明](ha-postgres-migration.md#ha-在线基础备份策略)准备账号、PG17 工具、复制连接和加密仓库。将说明中的示例 `app` 全部替换为页面显示的 32 位 Server ID，使用真实数据库系统标识。使用下列安装命令替代手工复制脚本、单元及启用定时器。先确认此机由单一管理员管理该实例，移除冲突的手工定时器覆盖项前先备份。下载文件经可信通道传输，独立核对内容。
3. 以下以 root 在可信仓库根目录运行，`SERVER_ID` 与 `POLICY` 分别为核准的实例 ID 和下载文件绝对路径。安装会更新本机共用服务模板。首次启用前应确认复制连接指向当前写主。持久化定时器可能立即补跑。

```sh
python3 -I -B scripts/install-ha-backup.py install
python3 -I -B scripts/install-ha-backup.py apply --server "$SERVER_ID" --policy "$POLICY"
systemctl list-timers "supabase-ha-backup@$SERVER_ID.timer"
journalctl -u "supabase-ha-backup@$SERVER_ID.service" -n 30
```

备份机拒绝低版本、同版本不同内容、身份不符和不符合模板的配置。应用前记录修订，失败时检查定时器是否已停，排除问题后重试同一份文件。禁用时同样保存、下载并应用。紧急停用可在备份机执行 `systemctl disable --now "supabase-ha-backup@$SERVER_ID.timer"`，正在运行的备份继续完成。保存、部署、备份成功是三个独立状态。Manager 不接收备份机实时执行回执。

## 地域角色安装

在可信源码目录运行 `make package-ha-region HA_PACKAGE=/tmp/ha-region.tar.gz`，指定一个不存在的文件名。将输出的 SHA-256 通过独立可信渠道交付。包中仅含地域安装器、三个角色所需的脚本、systemd 模板和分角色清单。镜像、系统依赖、配置、密钥和恢复数据需单独准备。

在各目标机上将 `EXPECTED_SHA256` 设置为独立取得的摘要。以下命令在校验通过后解包到新目录。后续安装命令在该目录内执行。

```sh
set -eu
printf '%s  %s\n' "${EXPECTED_SHA256:?}" ha-region.tar.gz | sha256sum --check -
work=$(mktemp -d)
tar -xzf ha-region.tar.gz -C "$work"
cd "$work"
```

仅在独立的 Linux 角色主机上使用同一可信版本，要求 Python 3.10+。下列命令分别在三台主机运行，每台只安装自己的角色。不会启动云操作或变更流量。记录返回的 SHA-256 清单。安装器拒绝覆盖内容不同的文件，升级前先核对当前任期并在独立窗口准备匹配的配置和摘要。

| 主机 | 安装命令 | 接管前准备 |
| --- | --- | --- |
| 独立授权机 | `sudo python3 -I -B scripts/install-ha-region.py guard` | [专用 EC2 和 S3 写权限、只读租约与撤权定时器](ha-guard.md)，[受信应用镜像和发布配置](ha-region-apps.md) |
| 独立见证机 | `sudo python3 -I -B scripts/install-ha-region.py witness` | [新 etcd 集群、独立见证和 proofSSH](ha-region-control.md)，与入口使用不同的受限密钥 |
| 专用入口与新地域控制器 | `sudo python3 -I -B scripts/install-ha-region.py site` | [隔离拓扑](ha-rebuild.md)、[关闭状态的 Nginx 和复核定时器](ha-site.md#独立授权机与持续检查) |

将安装回执与包内对应的 `manifests/site.json`、`manifests/guard.json` 或 `manifests/witness.json` 比对并异地留存。已有版本变更按[离线升级、核验和回退](ha-region-upgrade.md)处理。配置到位后分别执行[本机只读检查](ha-region-check.md)，再按角色手册复核远端权限、隔离与租约。

脚本安装在 `/usr/local/lib/supabase-ha/`。事先确认三地凭据和主机公钥、两个定时器状态及恢复清单。AWS 专用适配的 stage 会实际限制 IAM 写权限并停掉原站登记的 EC2 实例，必须具备明确的操作授权和完整的旧站资产清单。普通双向迁移使用[保留复制通道的写授权程序](ha-migration-guard.md)，要求两端所有业务写入均经过专用 systemd 网关，且已配置独立部署单元。不能套用地域停机策略。

## 三席维护

默认 Docker 部署按[停服换证](ha-preflight.md#停服更换整组证书)安排窗口。专用 Linux 环境配置好服务单元后可用[分阶段联合重载](ha-joint-reload.md)。[三席卷快照](ha-seat-snapshot.md)要求停服。[密码轮换](ha-password-rotation.md)需配置[三席 SSH 清单](ha-password-seats.md)。[共享池排空与复流](ha-pool-maintenance.md)适用于同一 Linux 宿主管理同一租户的全部池副本。

## 单机与远端项目保护

- 在项目所属的[运行时节点启用备份仓库](database-backups.md#远端节点仓库)，选用[独立副本、对象核对与演练历史](isolated-recovery.md)。保留策略见[过期备份清理](backup-schedule.md#逐份清理过期基础备份)。
- 本地文件后端可按[自动排空与采集](capture-local-point.md)配置专用卷和服务单元。外部版本化桶使用[对象历史保护](ha-object-history.md)。
- [异地隔离恢复](ha-region.md)可以同时提取项目密钥和入口配置，再在独立网络命名空间启动应用。切换流量前保留旧站隔离。

## 迁移、恢复与故障处置

- 双向迁移依次核对[对象](ha-storage-migration.md)和[数据库](ha-postgres-migration.md)配置，按[切换流程](ha-cutover.md)执行 stage，验证停写与身份后再 commit。响应丢失先查询 status。交接后有新写入必须从当前写主重新同步或恢复。
- 原站不可用时，从独立渠道恢复密钥和镜像，分别核对[控制面隔离快照](ha-region.md)和[PG17 与 S3 恢复包](ha-region-cluster.md)。原站写权限必须先被外部撤销。用[站点适配](ha-site.md)调用[三节点重建](ha-rebuild.md)，校验两个从库回放和对象目录。勿将旧控制面数据库直接上线。
- 专用 Nginx 适配会重启入口，长连接会断开。AWS 专用地域使用独立授权机，其他平台需提供匹配的授权程序。入口不可达、旧站防写失效、身份或回放不符时保持隔离。不得用固定回执跳过检查。
- 默认固定 A 为主库。首次重建前可配置 `"autoFailover": true` 启用[一次同步选主](ha-rebuild.md#允许恢复后自动选主)，并独立配置 `"archive": true` 启用[连续 WAL 归档](ha-region-archive.md)。激活后可在 [Manager 登记恢复集群](ha-region-report.md)。禁止复用旧任期或同时启用两个控制面。

## 发布状态

本地运行 `make test-ha-delivery` 会临时构建 Manager，检查三角色离线包和安装回退，并运行迁移与恢复流程的隔离测试。另运行 `make test-go`、`make test-web`、`make lint` 和 `make build` 检查应用兼容性。

本地覆盖私有创建、策略冲突与重试、对象及数据库交接、恢复种子至三节点路由切换的模拟流程。未完成[独立主机验收](ha-host-acceptance.md)与压测。最低实测 CPU、内存、磁盘与吞吐、恢复时间和数据损失窗口均待测，不能用预检示例替代。正式发布前需补齐这些结果、跨机升级和双向迁移记录及无源站恢复报告。
