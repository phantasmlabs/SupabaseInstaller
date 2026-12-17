# Manager 主备、授权仲裁与回滚

## 适用范围

| 故障 | 处理方式 | 仍需关注 |
| --- | --- | --- |
| Manager 工作进程退出 | 同机备用进程获得独占锁，打开原 SQLite 并接管 API 与私有授权套接字 | 未完成的请求可能中断。写入结果不明时先查状态 |
| 一个授权库成员退出 | 三节点 etcd 多数派选主后继续工作 | 选举期间可能暂时返回 503 |
| 两个授权库成员退出 | 不能确认多数派时停止签发和消费，不切回本地库 | 恢复原多数派后检查 ready，响应丢失的登录应重新开始 |
| 进程卡死、宿主机或本地卷损坏 | 锁不会因为探测超时被夺走。先隔离原主，再按[地域恢复手册](ha-region.md)离线恢复 | 同机模式不自动跨机接管。独占块卷部署见[跨主机手册](manager-relocation.md) |

## 单机双工作进程

先保存原镜像、安装参数、主密钥和升级前数据库副本。在维护窗口将 `MANAGER_FAILOVER=1` 写入现有 `deploy/.env`，按原参数重跑安装器。首次由旧版切换前先停旧 Manager，确认没有残留进程。安装器最后叠加 `deploy/docker-compose.manager-ha.yml`，要求 Docker Compose 支持 `!reset`。默认部署不变。

- 两个工作进程共用同一个本地 manager-data 卷。独占文件锁先于数据库迁移、后台任务和套接字监听。不要删除、替换锁文件或把 SQLite WAL 卷放到 NFS、跨主机共享文件系统。所有工作进程须运行同一镜像和配置。
- manager-front 继续发布原 Manager 端口，仅挂载专用 API 套接字卷，不持有 Manager 密钥。它直接转发字节，不缓存或重放写请求。两个 worker 的健康检查均检查当前主进程，不能据此判断备用进程是否能独立接管。另行监控前端和两个 worker 的运行数量。转发进程仍为单实例，依赖容器重启策略。
- 切换时检查 `/health/ready`、`/api/setup/status` 及登录网关的 `/health/ready`。已有管理员却提示首次设置时，先隔离服务并核对数据卷，不要重新初始化。进程崩溃不保证外部操作恰好执行一次，先核对未完成的安装、备份和配置任务。
- 关闭主备时先停止这套部署的 manager-front 和两个 worker，保留卷。移除该项目的旧转发容器，避免原端口被占用。恢复单副本配置后再启动，禁止新旧写入进程并行。

## 独立授权库

已有独立三成员 etcd 时，可在启用第三方登录的 Manager 上追加以下配置。安装器负责连接，不创建生产 etcd。每个成员应放在独立故障域，配置持久卷、双向 TLS、压缩和容量告警。不要复用 Patroni 仲裁集群、证书或授权。三地址须属于同一集群，服务证书须匹配对应主机名。

```dotenv
SOCIAL_ETCD_ENDPOINTS=https://grant-a.internal:2379,https://grant-b.internal:2379,https://grant-c.internal:2379
SOCIAL_ETCD_TLS_DIR=/etc/supabase/grant-client
SOCIAL_GRANT_EPOCH=replace-with-random-32-hex
```

1. 用 `openssl rand -hex 16` 生成 epoch，两台工作进程使用同一值。证书目录只放 `server-ca.crt`、`client.crt`、`client.key`，仅授权容器 UID 10001 读取。限制网络来源，客户端只需要本部署前缀 `/sbi/grants/<epoch>/` 的读写、事务与租约能力。提前验证 mTLS 和 etcd v3 JSON 网关权限。
2. 按原参数重跑安装器。授权覆盖文件为 `deploy/docker-compose.grant-quorum.yml`。手工 Compose 时使用相同项目名，依次加载基础、原有备份与登录覆盖、授权仲裁、Manager 主备覆盖。若未启用某个功能则省略该覆盖文件。检查最终配置时避免将包含密钥的渲染内容写入日志。
3. 只存储键摘要与加密载荷。每个作用域最多 2500 条，总计最多 10000 条。租约负责清理，消费使用原子删除取值并再次核对加密的过期时间。消费成功但响应丢失时，用户须重新登录。网关就绪探测读取多数派，不能代替实际写入或容量告警。
4. 切换存储后，正在进行的登录应重新发起。不要恢复旧授权库或回放其 WAL。控制面异地恢复、etcd 快照恢复或重建后，先隔离旧服务，生成全新 epoch，更新权限，再放流量。禁止回用旧 epoch。若回退 SQLite，先隔离旧的 social-grants.db 及 WAL、SHM，让服务使用新的空状态库。旧登录会话与短期授权码不同，必要时单独撤销业务会话。

## 备份、升级和回滚

- 按[控制面备份流程](ha-region.md)使用独立恢复密钥生成加密包。主密钥、恢复密钥、入口证书和备份分开保管。控制面包不含业务数据库、项目文件、授权库或主密钥。恢复命令 `manager restore-control-plane FILE NEW_DIRECTORY` 从标准输入读取恢复密钥。核对 inventory.json、完整性、渠道凭据解密、会话清理及隔离标记。恢复副本不能直接启动 Manager，禁止移除隔离标记。
- 升级前停止写入并停止所有 worker，另存完整的可回滚本地卷及配套版本配置。只在副本上运行新版本，验证管理员登录、项目清单和依赖状态后再开放写入。当前版本拒绝比自身更新的迁移版本，旧版未必有此保护。
- 回滚时先隔离升级后的卷和服务，使用升级前程序和升级前卷，在离线状态撤销原管理会话，使用全新的授权状态。不要让旧版直接打开升级后的库。恢复旧卷会舍弃切换后的变更，已有业务写入时必须先核对和补偿。此处验证了控制面版本切换，没有倒退项目 PostgreSQL 数据。

## 隔离复验

仓库根目录执行。Docker 测试仅面向本地 Unix socket。授权仲裁演练使用 [HA 实验环境](ha-lab.md) 的 arm64 镜像、已校验的离线依赖目录和临时 mTLS 证书，不启动业务 PostgreSQL。

```sh
docker build -t supabase-manager:ha-acceptance -f deploy/Dockerfile.manager .
python3 -I -B scripts/test-manager-failover.py
python3 -I -B scripts/ha-lab/grant_quorum.py "$work"
python3 -I -B scripts/test-manager-upgrade.py
go test -race ./apps/manager/cmd/manager ./apps/manager/internal/socialstate ./internal/social
```

2026-12-15 验收记录

- 同机临时 Compose 中轮流停止两个主进程，管理接口恢复分别为 0.20 和 1.20 秒。验证原管理员、唯一数据库持有者、旧主返回不抢占，以及本地授权码跨接管后仅能消费一次。探测使用临时健康端点替代 Provisioner，未挂载 Docker 管理套接字。
- 独立三节点 etcd 选主后，32 路并发消费恰好一次。跨作用域和跨 epoch 读取失败。失去多数派后就绪、签发与消费全部被拒，恢复多数派后旧码不可重放、新码可用。两组演练分开执行，未模拟多个宿主机同时故障。
- 离线构建 8575c27 及当前 Manager，控制面从迁移 16 升级到 61，恢复加密快照并核对隔离和会话清理，换回原程序和原始库后重新登录成功。单测另覆盖错误恢复密钥、损坏包、拒绝覆盖、渠道凭据解密、授权码排除和拒绝更新版本的库。
