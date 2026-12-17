# 专用主机的三席联合换证

适用在三台 Linux 主机上以专用账号直接运行 PostgreSQL、Patroni、etcd 及 Agent 的部署。必须有可用的用户级 systemd 管理器和本机 pg_ctl。普通 Docker Agent 的证书是逐文件只读挂载，必须使用[维护停服换证](ha-preflight.md#停服更换整组证书)。不要给容器挂载主机管理总线。

## 本机授权

按[单席接口](ha-preflight.md#postgresql-单席证书重载接口)设置 `NODE_HA_PG_RELOAD_DIR`。根目录、`data`、`tls` 均由服务账号独占，权限 0700。data 是运行中的原始 PGDATA。tls 中的文件是该席位实际在用的独立副本，均为 0600 普通文件，不使用软硬链接。以下各进程必须能重新读取目录中的替换文件。

| 使用者 | 需要的文件 |
| --- | --- |
| PostgreSQL、Patroni HTTPS、复制客户端与入口上游 | pg-ca.crt、pg-server.crt、pg-server.key |
| etcd | server.crt、server.key、client-ca.crt、gateway.crt、gateway.key、peer.crt、peer.key、peer-ca.crt |
| Patroni 访问 etcd | server-ca.crt、client.crt、client.key |

站点须提供下列固定用户单元。实例名为 `<scope>-<seat>`，例如 scope 是 `sbi-ha-` 加完整 Server ID，seat 是大写 A、B 或 C。各席独立运行，禁止在启动单元中初始化已有目录。

- `supabase-ha-etcd@.service` 的 stop 等待本席 etcd 完全退出，start 使用同一成员目录和本机 tls。
- `supabase-ha-patroni@.service` 的 reload 只向此实例发送 SIGHUP，保持 PostgreSQL 进程与角色不变。
- `supabase-ha-refresh-clients@.service` 是可重复执行的 oneshot。重新加载本席 Patroni 的 etcd 客户端、复制连接和业务入口信任，并等待新连接生效。
- `supabase-ha-verify-ingress@.service` 是独立的 oneshot。以新连接复核本席入口 TLS、上游写入归属、复制状态和拒绝已退役凭据。任一条件不满足以非零退出。不要用仅检查进程存活的单元代替。

在每席的 reload.json 写入本阶段 Manager 预览给出的本席 SHA-256 和以下主机参数，文件权限 0600。示例为 A。成员与集群 ID 采用十进制字符串，请从可信登记信息获取。两个对端地址必须是各自真实的私网 IPv4 客户端端口。角色变更后先核对任期，重新审批本地配置。

```json
{
  "sha256": "<本席联合换证请求摘要>",
  "endpoint": "127.0.0.1:5432",
  "joint": {
    "client": "127.0.0.1:2379",
    "peer": "127.0.0.1:2380",
    "patroni": "127.0.0.1:8008",
    "cluster": "123456789",
    "member": "101",
    "systemId": "7450000000000000001",
    "role": "primary",
    "voters": [
      {"seat":"B","address":"10.0.0.2:2379","id":"102"},
      {"seat":"C","address":"10.0.0.3:2379","id":"103"}
    ]
  }
}
```

## 切换与回退

三席均完成候选分发和双信任核验后选择联合模式，按 0、3、6、9 三个相邻阶段分批执行。每进入一个新阶段都要更新每席授权。只允许一个管理端推进。滚动期间不得同时做主备切换、扩缩容、升级或第二次换证。

Agent 在本席 etcd 重启前经 mTLS 向另外两席分别发起线性一致读和成员列表请求，检查三名投票成员及身份。随后复核本席 etcd 客户端和 peer 接口、SQL 与 Patroni 的实际叶证书、数据库系统标识和角色，再更新客户端文件并要求站点复核入口。任一步失败时不要推进下一席。核对原授权、进程与回执后按同一步重试。已经确认的完整阶段可申请相邻反向操作。不可直接删除任一代凭据或将未确认状态标为成功。

本地测试使用临时证书和模拟回执，现场须验证单元实际绑定、换证期间的业务请求、连接重建和旧根拒绝情况。
