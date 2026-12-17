# 三席 PostgreSQL 轮换的连接清单

按 [Manager 维护流程](ha-password-rotation.md)操作。执行端使用同一版本的 Manager CLI 与私有配置文件。需要本机 /usr/bin/ssh、三台目标上的 /usr/bin/docker、已安装的受管 Patroni 容器及启用 writer HBA 的 PostgreSQL 17。不要把 SSH 身份或清单放入 Web 静态目录、项目工作区、容器标签或共享日志。

## 三席登记

在可信控制端准备以下 JSON，文件使用 0600 权限和绝对路径。identity 指向受保护的专用 SSH 密钥，knownHosts 预先通过独立渠道核验主机公钥。密钥及清单由执行用户或 root 持有。路径禁止包含软链接或可被其他用户修改的目录，客户端不读取用户 SSH 配置、不转发端口、不使用交互式认证。SSH 账户须有权限在本机检查登记容器和执行受控容器维护。Docker 控制权限相当于主机特权，限专用维护账户。

```json
{
  "scope": "sbi-ha-<32 位 Server ID>",
  "leader": "A",
  "etcdClusterId": "<当前 etcd 十进制集群 ID>",
  "seats": {
    "A": {
      "peer": "operator@a.internal",
      "identity": "/secure/a.key",
      "knownHosts": "/secure/hosts",
      "containerId": "<A 的完整容器 ID>",
      "image": "sha256:<实际镜像 ID 的 64 位小写十六进制>",
      "ownerLabel": "<A 的受管标签值>"
    },
    "B": {
      "peer": "operator@b.internal",
      "identity": "/secure/b.key",
      "knownHosts": "/secure/hosts",
      "containerId": "<B 的完整容器 ID>",
      "image": "sha256:<实际镜像 ID 的 64 位小写十六进制>",
      "ownerLabel": "<B 的受管标签值>"
    },
    "C": {
      "peer": "operator@c.internal",
      "identity": "/secure/c.key",
      "knownHosts": "/secure/hosts",
      "containerId": "<C 的完整容器 ID>",
      "image": "sha256:<实际镜像 ID 的 64 位小写十六进制>",
      "ownerLabel": "<C 的受管标签值>"
    }
  }
}
```

用实际值替换所有占位符。A 的受管标签为 io.supabase-manager.ha.primary，B/C 为 io.supabase-manager.ha.standby。标签标识初始容器身份，leader 必须填写当前持有租约的实际席位。每个容器的 ID、镜像 ID、名称和标签都要从可信部署记录独立核准。清单不包含数据库密码。

## 维护约束

1. 保留三台运行中的 Patroni 和 etcd，先核验数据库备份。排空所有业务入口，停止应用、连接池、写代理、后台任务和 Realtime。禁止并发切主、修复、容器替换或复用此维护窗口。确保两台从库持续通过 TLS 接收 WAL。确认没有待提交的两阶段事务和其他业务会话。
2. 执行 Manager 的 apply。三席分别读取 etcd 并核对同一领导任期，核对运行配置与原密码或同次轮换的新密码。只有实际写主执行 SQL 事务。角色涵盖 supabase_admin、authenticator、supabase_auth_admin、supabase_storage_admin、supabase_functions_admin、pgbouncer、ha_pool_meta 及 ha_repl。仅当 postgres 使用同一口令时才随之更新。独立的单例及 Realtime 凭据由 Manager 保持不变，避免破坏现存租户身份。
3. 事务只发送预计算的 SCRAM 校验串。密码经 SSH 和容器标准输入传递。更新各席 tmpfs 中的 Patroni、REST 和复制凭据并热重载。三席分别核对 SCRAM 校验串、SQL 系统标识、主从状态、复制连接和 TLS。使用新凭据新建应用、连接池元数据与物理复制连接，复查数据库身份。全部通过后 Manager 才确认变更。
4. 事务成功后可能仍有某席未更新。失败时维持停写，通过同一配置与运行编号恢复，不要创建新轮换或手工覆盖 Manager 密钥。先排查 SSH 连接、etcd 任期、主从状态和 WAL 回放，再按 Manager 手册重试或回退。若机器或容器身份已变，旧配置会拒绝操作，须保持隔离并独立恢复受信拓扑。恢复流量前重新启动依赖数据库密码的服务并复核连接。

本地运行 `go test ./internal/hapgprimary -run Password`。测试覆盖配置绑定、排空审批后的三席顺序、任期漂移、SQL 已提交后重试、混用校验串及运行配置替换，未连接实际主机。
