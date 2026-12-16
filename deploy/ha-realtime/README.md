# Realtime 单活与写主接管

适用于空白 HA 实验项目。Manager 负责首次生成凭据，后续接管由各席本机服务和写许可完成。每台主机运行一个监督进程，只有得到本席写许可且持有数据库会话锁的席位可以启动 Realtime。一个 Agent 对应一个项目。单机安装沿用原 Compose。

## 准备

1. 三席都已配置 [本机写入口和三席写地址](../../docs/operations/ha-preflight.md)，允许 Agent 本机连接同席写入口。确认每席 PostgreSQL 已加载含 `hostssl postgres ha_realtime all scram-sha-256` 的写入口 HBA，`wal_level=logical` 且逻辑槽、WAL 发送进程有余量。旧版数据库需按维护流程加载新版 HBA。禁止通过负载均衡器或其他席位冒充本席许可。
2. 在已启用集群模式且可以读取现有数据库和主密钥的 Manager 环境执行 `manager prepare-ha-workload realtime <server-id> /tmp/realtime.env`。替换服务器 ID，目标必须是不存在的新文件。通过受控渠道将文件原样分发到三席的 `/etc/supabase/realtime.env`，归 root 所有，权限 0600。清理中转副本。每席必须使用相同的 DB_PASSWORD、DB_ENC_KEY、API_JWT_SECRET、SECRET_KEY_BASE 和 ANON_KEY。不要将文件内容粘贴到日志或命令行。
3. 先在仓库根目录运行 `python3 -I -B scripts/render-ha-realtime-prepare.py > realtime-pg17.sql`，确认命令成功。它从本地 v2.177.1 镜像提取 PostgreSQL 17 租户结构并核对 SHA-256。把生成文件安全传到管理端，用 supabase_admin 在当前写主的 `postgres` 库通过独立交互式 psql 会话执行一次 `\i /绝对路径/realtime-pg17.sql`。密码提示中输入上述文件的 DB_PASSWORD。该脚本创建专用逻辑复制角色、首次启动登记表和空发布，已有非空 Realtime schema 会被拒绝。该角色具备复制及数据库内创建对象的权限，须限制凭据访问。仅把需要订阅的业务表加入 `supabase_realtime`，为 `ha_realtime` 授予所需 schema 的 USAGE 和表的 SELECT，核对 anon、authenticated 的 RLS 和访问授权。确保准备结果已复制到备席。
4. 每席准备 Linux、Docker、iproute2、Python 3.10+、`python3-psycopg2`，以及该项目内部 bridge 或可附加的内部 overlay 网络。预先核验并导入 `supabase/realtime:v2.177.1` 和含 Python 3.10+ 的中继镜像，如 `python:3.13-alpine`。用 `docker image inspect --format '{{.Id}}' 镜像名` 取得本机完整镜像 ID。运行时禁止拉取。项目容量应包括一个专用锁连接、5 个元数据池连接、租户 CDC、订阅、迁移和清理所需的额外连接，确保本席写入口限额也有余量。
5. 将项目当前的 PostgreSQL 公共 CA 放到各席 `/etc/supabase/pg-ca.crt`，归 root 所有，权限 0600 或 0644。监督进程校验有效期、项目范围及数据库席位主机名。更新证书后同步替换 CA 并重启服务。

## 安装

在每席创建 root 持有、权限 0600 的 `/etc/supabase/realtime.json`。路径须为绝对路径，不可用符号链接。将下例的网络名和两个镜像 ID 替换为真实值，B、C 席将 pgName 分别改为 `pg-b`、`pg-c`。

```json
{
  "network": "sbi-ha-<32位项目服务器ID>",
  "image": "sha256:<Realtime镜像的64位十六进制ID>",
  "relayImage": "sha256:<中继镜像的64位十六进制ID>",
  "pgName": "pg-a",
  "envFile": "/etc/supabase/realtime.env",
  "pgCA": "/etc/supabase/pg-ca.crt"
}
```

从仓库根目录执行。检查只覆盖本机配置及依赖，systemd 运行状态无法单独证明租户已就绪。

```sh
sudo ./scripts/install-supabase-node.sh workloads check realtime
sudo ./scripts/install-supabase-node.sh workloads install realtime
sudo ./scripts/install-supabase-node.sh workloads status realtime
```

在受管 HA Edge 启用写许可探测，并设置 `HA_EDGE_REALTIME_ANON_KEY` 为同一项目的 ANON_KEY。双入口使用相同值。Edge 经项目私网访问对应的 `managed-realtime-a:4000`、`managed-realtime-b:4000` 或 `managed-realtime-c:4000`，由租户探针决定是否接流量。禁止从项目网络直接访问内部进程端口 4001 或将其发布到宿主机。

## 授权、退出和恢复

- 监督进程从本机 Agent 标签读取三席地址，并结合本机 IP 和 pgName 确认唯一同席写入口。备席等候。建立通过项目 CA 完整校验的 PostgreSQL 会话后，先检查读写状态和逻辑 WAL，再取得会话级咨询锁。锁会话不重连。数据库跨任期隔离依靠原有仲裁、写许可和旧主隔离，咨询锁只能防止同一写主内的并发启动。
- Realtime 与前端中继共享网络命名空间，元数据和租户 CDC 固定连接 `127.0.0.1:5432`。本机回环与私有 Unix 套接字内使用 PostgreSQL 明文协议，宿主机中继在发送任何启动包之前通过项目 CA 验证同席写入口后的 PG TLS。没有直连备库的备用路径。
- [固定版本的上游初始化脚本](https://raw.githubusercontent.com/supabase/realtime/v2.177.1/priv/repo/seeds.exs)会重建同名租户。因此执行器只为首次空白数据库启用初始化，持久登记项目和凭据指纹。已有受管租户接管时复用记录。遇到未知租户、多租户或凭据不一致会停下，既有安装迁移与密钥轮换需单独维护。
- 写许可撤回会断开锁和应用 SQL，监督进程关闭转发并回收容器。宿主机监督进程异常退出时，中继因控制套接字断开或心跳超时关闭 4000。systemd 重启后核对本机专有名称和所有权标记，只清理受管残留。新写主独立复核授权并启动。客户端需用有效令牌重连、重新订阅，并根据业务游标补读断线期间的数据。
- 维护时在三席执行 `sudo ./scripts/install-supabase-node.sh workloads stop realtime`，确认无单活进程后再进行数据库或网络清理。本服务不负责生产压测、跨地域切换或客户端事件补偿。
