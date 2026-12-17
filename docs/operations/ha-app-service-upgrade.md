# 为已有实验集群启用应用数据库角色

此工具只处理已有 PostgreSQL 17 实验集群，单机安装及新版新建集群无需执行。升级保留原数据库、卷、系统 ID 和应用密码。需要旧集群原有的 Manager 主密钥及节点状态，不要传递或手工输入数据库密码。

## 准备

1. 备份并检查恢复点，安排维护窗口。将主库切回 A，确保三席在线，etcd 有仲裁，没有待执行的切换。
2. 按[集群操作指南](ha-preflight.md)排空并停止网关、应用与写代理，再依次停止备库 B、C 和主库 A。保留 etcd、工作目录、证书和数据库卷。
3. 更新三台 Agent，保留原有写代理支持。按原记录启动 A，再恢复 B、C 和写代理，确认两席都处于流复制状态。此过程让 Patroni 从升级后的 Agent 取得新访问规则。如果原集群启动时已经加载了允许 Auth、Storage 和 Supavisor 的新版 writer HBA，可跳过数据库组重启。严格同步模式下不要在备库未就绪时执行升级。
4. 从 Manager 下载 **Server manifest**，在数据库初始化记录中复制十进制 **System ID**。在 A 的 Docker 主机上使用本版本源码及 Python 3 运行下列命令。清单和系统 ID 必须来自同一个 Server。

## 检查和执行

将文件名和示例系统 ID 替换为实际值。默认使用只读事务。

```sh
python3 -I -B scripts/upgrade-ha-app-services.py --manifest /path/to/server-manifest.json --system-id 12345678901234567890
```

`ready` 表示数据库角色已就绪。`upgrade-required` 表示需要提交升级。仅在第二种情况下添加 `--apply`。

```sh
python3 -I -B scripts/upgrade-ha-app-services.py --manifest /path/to/server-manifest.json --system-id 12345678901234567890 --apply
```

工具通过容器内部的 Patroni 配置核对清单与复制凭据的绑定，验证本机 TLS 连接、系统 ID、主库角色、访问规则和 etcd 领导租约。它在同一事务中将仍使用旧 MD5 校验值的 authenticator、Auth 和 Storage 账号改为 SCRAM，并为 Supavisor 创建专用 `ha_pool_meta` 和 `_supabase._supavisor`。不会覆写未知凭据或接管已有业务对象的外来 schema。

收到 `upgraded` 后，再次执行只读检查，确认返回 `ready`。若命令中断或结果未知，先重新检查，确认集群稳定后再重试。遇到访问规则过旧、凭据不一致或已有同名角色冲突时，核对版本和资源归属，不要删除或重建现有角色、schema 或卷。确认备库追平后，按[应用服务配置](ha-preflight.md#在新实验集群启用-authstorage-和-supavisor)启动应用及网关。

## 本地回归

`go test ./internal/hapgprimary -run TestAppServiceUpgradeBinding` 使用模拟的 Docker 与主库调用验证目标绑定、旧 HBA 拒绝和失去租约时中止。另可在已缓存 arm64 HA 实验软件包与镜像的环境使用 `python3 -I -B scripts/test-upgrade-ha-app-services.py /path/to/cache`。该测试在无网络的临时 PostgreSQL 17 容器内验证 SQL 转换、事务回滚、重复执行和冲突拒绝，不会连接现有集群。
