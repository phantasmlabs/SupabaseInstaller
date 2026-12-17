# 共享租户的 Supavisor 入口维护

适用于一台专用 Linux 主机独占管理同一租户的全部池副本。每个副本有源、目标两个容器，分别指向同一个数据库集群的旧、新写入口。所有客户端只能经本服务连接。不要允许应用直接访问桥网络和宿主机回环端口，不要与其他控制器或跨主机池副本共管这个租户。锁仅在本机有效。

Agent 默认部署的每席独立租户仍由 Agent 管理。它们在应用重启时先用新 CA 验证上游，再在事务锁内校验租户和 authenticator 身份、更新密码及 CA。不要把这些容器注册到本服务。

## 安装

在 Linux 主机安装 Docker 和 PostgreSQL 客户端，确保 /usr/bin 或 /bin 下可找到 docker、psql。准备与 provisioner 渲染的 Supavisor 2.9.5 相同的启动配置和脚本。每对容器应使用同一个镜像 ID、独立可信 Docker 网络、同一租户 ID 和凭据。POSTGRES_HOST 和 POSTGRES_PORT 分别对应 From、To，POSTGRES_DB 为 postgres，DATABASE_URL 使用 ecto 协议、supabase_admin 和对应写入口的 /_supabase 库，密码与 POSTGRES_PASSWORD 一致。通过受保护的环境文件传入凭据。

两端均设 restart=no，不启用特权、自动删除或其他端口映射。示例仅映射 127.0.0.1:25432 到 5432 和 127.0.0.1:26543 到 6543。每对使用不同的宿主端口。初始仅源容器运行，目标只创建。该 Docker 引擎中所有基于指定镜像的容器均须列入清单，包括已停止的容器。

将以下 pool.json 中的占位值分别替换成 _supavisor.tenants.id、实际 external_id、镜像 ID 和完整容器 ID。监听地址应绑定本机私网地址。

```json
{
  "TenantID": "12345678-1234-4234-8234-123456789abc",
  "ExternalID": "demo",
  "Network": "private-db",
  "Image": "sha256:<64位小写十六进制>",
  "From": {"Host":"writer-a","Port":5432},
  "To": {"Host":"writer-b","Port":5432},
  "Replicas": [{
    "Name":"pool-a",
    "Source":"<源容器完整ID>",
    "Destination":"<目标容器完整ID>",
    "Session":"10.0.0.1:5432",
    "Transaction":"10.0.0.1:6543",
    "SessionPort":25432,
    "TransactionPort":26543
  }]
}
```

```sh
go build -o ha-pooler ./apps/provisioner/cmd/ha-pooler
sudo install -D -m0755 ha-pooler /usr/local/lib/supabase-ha/ha-pooler
sudo install -d -m0700 /etc/supabase-ha-pool/demo
sudo install -m0600 pool.json /etc/supabase-ha-pool/demo/pool.json
sudo install -m0644 deploy/systemd/supabase-ha-pool@.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now supabase-ha-pool@demo
pool_control() { sudo /usr/local/lib/supabase-ha/ha-pooler /etc/supabase-ha-pool/demo "$1"; }
pool_control status
pool_control open-source
```

## 切换和恢复

每次服务启动默认隔离。status 返回入口是否开放、入口客户端数 ingressClients 和每个池的连接数 Clients，两组观测可能重叠。open-source 或 open-target 会校验当前租户、全部副本和两种端口的可写 SQL 探测后复流。

- 执行 `pool_control move` 将入口隔离，等待客户端自然退出，停池，修改租户写入口，再启动目标并验证复流。反向切换使用 rollback。
- 失败时先运行 status，预检失败可能保留原有流量。若名为 sbi-ha-pool-加租户 UUID 的维护容器仍在运行，等它结束。确认数据库修改已提交后，用 resume 或 resume-rollback 继续对应方向，避免重放修改。若未提交，按原方向重新执行 move 或 rollback。
- drain 隔离并等待排空，stop 还会停止池。专用共享租户参与数据库密码轮换时先 drain 和 stop，再按 Manager 的 rotate-ha-password 流程完成全项目停流和轮换。move 仅更改写入口。独立部署的共享池需同步更新凭据、重建容器并替换清单，重启服务后验证复流。不要将密码放入命令参数或清单。
