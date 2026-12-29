# 异地恢复 HA 数据库与外部对象

> 历史记录。原生 HA 实验、离线迁移和区域恢复工具已退出主线，以下旧命令不适用于当前发行包。当前操作见 [V3 手册](k3s-v3.md)。

[区域工具](../../scripts/ha-region-cluster.py)从停写的 PostgreSQL 17 写主和 S3 租户采集全量数据，可在没有源站、旧 Manager 或原对象仓库的环境中恢复到独立目录和新的 S3 存储。它只产生一个隔离的数据库种子。复本创建、服务启动、写权限与域名切换须另行协调。只支持采集时刻的当前对象集合，不含历史对象版本和任意时间点回放。

## 采集

使用可信 Linux 主机、Python 3.10+、psycopg2、支持条件写的 boto3 和 PostgreSQL 17 工具。所有路径均为绝对路径，输出父目录权限 0700。包内含**明文数据库与对象**，在加密卷上创建和保存，使用受保护的通道传输，限制读取权限。不要将密钥与包一起保存。

1. 使用[数据库复制手册](ha-postgres-migration.md)的独立复制服务配置。另用环境变量 `PGSERVICEFILE` 指定用于查目录的 libpq 文件，服务需以 verify-full 连接同一写主和项目数据库，能读取系统标识并锁定 Storage 两张表。使用独立的只读 S3 身份。配置文件 `source.json` 取[对象迁移配置](ha-storage-migration.md)中单个 S3 端点，权限 0600。例如

```json
{"kind":"s3","endpoint":"https://source.example.org","bucket":"store","region":"us-east-1","tenant":"0123456789abcdef0123456789abcdef","service":"catalog"}
```

2. 从可信清单核对项目、租户和写主系统标识。在整个采集窗口排空外部写入、后台任务、直连数据库和对象写入，保持写主稳定。参数记录操作者确认，脚本不会代为停写。工具校验对象与数据库目录，流式复制数据库与 WAL，核对数据库身份和物理备份，再次复查对象与目录。前后快照不能识别途中写入后又还原的情况。每个对象最大 50 MiB，受支持的属性与对象迁移工具一致。

```sh
export PGSERVICEFILE=/secure/catalog.conf
python3 -I -B scripts/ha-region-cluster.py \
  --bundle /encrypted/region-01 --bin-dir /usr/lib/postgresql/17/bin \
  --s3 /secure/source.json --project-id app --system-id 7412345678901234567 \
  --target-isolated pack --service-file /secure/source.conf \
  --service migration-source --writers-drained
```

3. 仅在收到 `packed` 后通过独立可信渠道保存返回的 `manifestSHA256`、项目与系统标识。摘要覆盖清单、数据目录结构和所有对象内容。保留原始权限、空目录和文件，独立保存数据库与签名密钥、镜像、Functions、配置和 Manager 恢复材料。

## 无源站还原

目标 S3 使用独立的存储、相同租户编号和限定该租户的写入身份，必须为空。配置格式与源相同，service 仅作标识。目标数据库目录与 S3 必须隔离，禁止应用写入。不要把介质中的清单自行计算所得摘要当作可信 PIN。

```sh
python3 -I -B scripts/ha-region-cluster.py \
  --bundle /encrypted/region-01 --bin-dir /usr/lib/postgresql/17/bin \
  --s3 /secure/target.json --project-id app --system-id 7412345678901234567 \
  --target-isolated restore --manifest-sha256 "$PIN" --target /secure/candidate
```

工具复制私有 `pgdata/`，重验备份、系统标识和全体对象后，使用条件创建写入新租户并回读比对。成功时 `isolated.json` 记录项目、系统标识、清单摘要、对象数、目录摘要与目的配置摘要。失败可能留下部分数据库目录和对象，应保持隔离，排查后换用新的空目标。禁止直接启动复制的旧配置。按数据库复制手册恢复外部密钥与配置、重建节点身份和复制拓扑，复核唯一写主、旧地域隔离和应用身份后再安排流量切换。

本地执行 `python3 -I -B scripts/test-ha-region-cluster.py`。测试使用临时目录、模拟数据库与内存对象仓库，覆盖移除源后恢复、篡改、身份不符和非空目标保护。
