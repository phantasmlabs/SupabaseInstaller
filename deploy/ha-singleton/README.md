# 在写主节点运行隔离任务

先在三席安装 [SQL 和 S3 专用入口](../../docs/operations/ha-preflight.md#接管后的写入隔离与恢复)。每台 Linux 节点需要本地 Docker、Python 3、iproute2 和独占的用户自定义 bridge。下例对应 A 席源地址 `10.42.2.11`。先确认子网未被占用，与数据库、节点和负载均衡器的网段无重叠。禁止其他工作负载加入这张桥。保留节点入口防火墙规则，仅允许本席任务地址访问两个专用端口。

```sh
docker network create --driver bridge --subnet 10.42.2.0/24 ha-task
scripts/run-ha-singleton.py --bridge ha-task \
  --relay-image "$(docker image inspect --format '{{.Id}}' python:3.13-alpine)" \
  --task-image "$(docker image inspect --format '{{.Id}}' my-task:approved)" \
  --pg-name pg-a --s3-name objects.example.internal \
  --env-file /etc/supabase/ha-task.env
```

两张镜像均需提前导入并核验。中继镜像须包含可信 Python 3.10+。任务镜像须支持 UID/GID 10001、只读根目录及默认启动命令。任务环境文件必须由运行用户持有，权限 0600，使用专用数据库和对象存储凭据。镜像内准备所需 CA 证书，PGSSLROOTCERT 指向项目 CA，S3 使用路径样式访问，校验原始证书域名。启动器设置 PGHOST、PGHOSTADDR、PGPORT、PGSSLMODE 和 HA_STORAGE_S3_ENDPOINT。任务应使用这些变量，避免将密钥写入输出。

启动器从本机 Agent 标签和私网 IP 识别席位，在本席 SQL 入口返回 PostgreSQL SSLRequest 确认后才启动任务。任务与前端共享禁网命名空间，通过回环端口和两条固定 Unix 套接字访问本席写入口。只有后端中继加入专用桥。应用端仍需校验证书并认证。写许可撤回时连接关闭，已提交操作须对账。未启用调度时，运行中的任务须自行处理断连。

命令在前台等待任务结束，返回任务退出码，正常退出时清理本次容器与中继卷。先停止启动器再更换节点配置。本机并发启动时，仅取得独占锁的启动器可以继续。临时隔离测试可用 `HA_SINGLETON_DOCKER=1 python3 -B scripts/test-ha-singleton.py`，使用已缓存的 Studio 镜像提供 Python 和模拟服务。

## 随写主切换的常驻服务

在三席预置相同的任务镜像、任务名和调度数据库。每席独立运行 [systemd 单元](supabase-ha-singleton.service)，只有通过本席写许可并取得 PostgreSQL 会话咨询锁的节点才启动任务。写主切换后，旧连接被关闭，旧中继退出，启动器终止任务。新主通过同一组检查后接管。任务需能从持久化进度恢复，已提交的外部操作仍需幂等处理。

1. 从仓库根目录运行安装器。调度模式的可信中继镜像还需预装 psycopg2 2.9 和支持 TLS 的 libpq。专用 SQL 和 S3 连接上限至少设为 2，其中一个 SQL 名额用于调度会话。每台机器同一时间只支持一组隔离任务。
2. 可在集群 Manager 容器中执行 `manager prepare-ha-workload singleton <server-id> /tmp/ha-scheduler.json`，为同一项目生成独立且可重复取得的调度凭据。命令只写新文件，权限 0600。在可写的 `postgres` 数据库由管理员用 psql 执行一次 [prepare.sql](prepare.sql)，按提示输入文件中的口令。已有独立角色可沿用原配置。用受控渠道将调度凭据写到各席 `/etc/supabase/ha-scheduler.json`，内容格式为 `{"database":"postgres","user":"ha_job_scheduler","password":"<独立密码>"}`。该文件和任务自身的 `ha-task.env` 须由 root 持有，权限 0600，彼此分开。将项目 PG 公共 CA 放入 `/etc/supabase/pg-ca.crt`。这两个调度挂载只提供给后端中继。
3. 在各席创建 root 所有的 `/etc/supabase/ha-singleton.conf`。将示例中的两个镜像 ID 换成本地完整值，三席分别使用 `pg-a`、`pg-b`、`pg-c`。确保旧任务已停止后再启用。

```ini
BRIDGE=ha-task
RELAY_IMAGE=sha256:<可信中继镜像完整 ID>
TASK_IMAGE=sha256:<任务镜像完整 ID>
PG_NAME=pg-a
S3_NAME=objects.example.internal
JOB_NAME=outbox-worker
RUN_ARGUMENT=
```

```sh
sudo ./scripts/install-supabase-node.sh workloads check singleton
sudo ./scripts/install-supabase-node.sh workloads install singleton
sudo ./scripts/install-supabase-node.sh workloads status singleton
```

备席无法取锁时等待重试。守护连接每 0.5 秒检查一次写主，单次最长等待 2 秒。连接失效后整个中继退出，不给旧任务重连机会。常驻任务自行退出时，systemd 会在 5 秒后重新争取授权。完全停用时应先在所有席位执行 `sudo ./scripts/install-supabase-node.sh workloads stop singleton`。

`check` 离线检查配置字段、调度文件、权限与 CA 是否可加载。安装器将运行文件复制到 `/opt/supabase-ha-workloads/singleton`。旧版手动安装的同名 systemd 单元需先停用、核对并移出单元目录，避免覆盖未托管的服务。

启动器在 root 的 `/var/lib/supabase-manager/ha-singleton` 或普通用户的 `~/.local/state/supabase-manager/ha-singleton` 持有本机锁，并在创建中继之前保存本次启动的随机标识。遇到断电或强杀时，下次启动先检查遗留容器的标识，匹配后按任务、前端、后端和中继卷的顺序清理，再向写主申请授权。无标识、标识不符或本地记录异常时拒绝继续。应核对旧任务和业务结果，保留状态目录供排查。不要在运行中删除或复制该目录。

## 一次性任务

仅用于配置了严格同步复制的项目。先由数据库管理员在调度库执行一次 [claims.sql](claims.sql)。在三席设置完全相同的 `JOB_NAME` 和 `RUN_ARGUMENT=--run-id=2026-12-14-batch-01`。任务可从 `HA_JOB_NAME` 和 `HA_JOB_RUN_ID` 读取标识。切换任务时先停止三席旧服务，分发配置后再启动。

启动器在放行任务前提交唯一认领，要求 PostgreSQL `remote_apply`，不会在仅异步复制时放行。认领后即使容器尚未启动就中断，原 ID 也不会自动重放。退出码 77 表示已认领，78 表示一次性任务返回失败。认领记录只证明已授权，不能证明业务执行成功。恢复备份、人工重置复制策略或丢失认领记录后，必须先对账，再决定是否启用新 ID。

离线测试可使用 `HA_LAB_CACHE=/path/to/pinned-cache python3 -B scripts/test-ha-singleton-guard.py`，需要已有 ARM64 实验包缓存与项目指定的 PostgreSQL 镜像。测试在禁网容器中使用两套临时 PostgreSQL 实例核对 TLS、互斥、撤权和同步认领重放。
