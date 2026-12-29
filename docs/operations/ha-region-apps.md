# 新地域私有应用部署

> 历史记录。原生 HA 实验、离线迁移和区域恢复工具已退出主线，以下旧命令不适用于当前发行包。当前操作见 [V3 手册](k3s-v3.md)。

[应用工具](../../scripts/ha-region-apps.py)供独立的 [guard](../../scripts/ha-guard.py) 调用。适用于 [恢复拓扑](ha-rebuild.md) 的独立 A 主库、两个 TLS 从库和独立 S3 租户。恢复入口在部署期间保持关闭。部署由同一 Docker Compose 项目管理，固定一个应用 Docker context，不提供多应用主机调度。仅接受 region 操作。

## 准备材料

- 在授权机安装 Python 3.10+、Docker CLI 与 Compose v2，配置能访问 A 主库及应用机的独立 Docker contexts。应用机预载发布版本的全部镜像，使用完整仓库名和不可变 manifest 摘要。镜像必须兼容目标平台。部署不拉取或构建镜像。
- 准备可信的、权限为 0600 的应用配置和发布文件。由授权程序运行账号持有，绝对路径，不经链接。配置包含此次重建使用的完整 `rebuild` JSON 对象和目标 `s3` JSON 对象，必须与已核对的配置逐字段一致。不要把配置文件路径代替对象传入。切换计划摘要是 [ha-cutover](ha-cutover.md) 的规范化 JSON 摘要。发布文件摘要使用原始字节 SHA-256。配置摘要由 guard 独立固定。
- 为本次尝试准备独占空的 0700 状态目录。应用机必须能接入恢复数据库的内部网络和单独的应用网络。应用网络需能访问目标 S3，限制其他出站通信。将私网网关端口限制为仅专用 Nginx 及获准探针可达。不能依靠 Docker 私网地址代替访问控制。
- 以下为配置结构，省略的对象应由恢复材料完整填入。目标地址与站点适配器的 `target` 保持一致。网络名称和 ID 可用对应 context 的 `docker network inspect` 核对。

```json
{
  "plan": "<计划摘要>",
  "context": "recovery-apps",
  "state": "/secure/attempt-01/apps",
  "release": "/secure/attempt-01/services.json",
  "releaseSHA256": "<发布文件摘要>",
  "target": "10.5.1.10:8000",
  "databaseNetwork": "pg-recovery",
  "edgeNetwork": "private-apps",
  "edgeId": "<应用网络完整 ID>",
  "rebuild": {},
  "s3": {}
}
```

## 发布文件

使用已批准的私有 Compose 服务 JSON，顶层直接为服务名映射。每个服务必填 `image`、`environment` 字符串映射和 `healthcheck`。可选 `command`、`entrypoint`、`user`、`volumes`。使用完整字面量，无环境插值。工具生成项目名、网络、私网端口、权限限制和尝试标识。镜像需在移除 Linux capabilities、禁止提权的条件下运行。应用及函数代码、网关路由和探针须随受信镜像一同交付。禁止将部署密钥、发布文件或完整 inspect 输出写入日志。Docker 管理员可读容器环境。

| 服务 | 部署约束 |
| --- | --- |
| gateway | 必需。监听 8000，按原域名和应用服务名路由。健康检查验证私网 API 及上游身份。只发布此服务的私网端口 |
| rest | 必需。`PGRST_DB_URI` 使用 authenticator，`PGRST_JWT_SECRET` 与恢复签名材料完全一致。健康检查应执行数据库请求并保留连接池 |
| storage | 必需。`DATABASE_URL` 使用 supabase_storage_admin，`AUTH_JWT_SECRET` 与签名材料相同。`STORAGE_BACKEND=s3`，`GLOBAL_S3_ENDPOINT`、`GLOBAL_S3_BUCKET`、`TENANT_ID`、`REGION` 与目标配置一致。配置专用 `AWS_ACCESS_KEY_ID`、`AWS_SECRET_ACCESS_KEY`、`AWS_EC2_METADATA_DISABLED=true`。健康检查只读访问，激活前目标禁止写入 |
| auth | 可选。`GOTRUE_DB_DATABASE_URL` 使用 supabase_auth_admin，`GOTRUE_JWT_SECRET` 与签名材料相同，`API_EXTERNAL_URL` 为原站 HTTPS origin |
| functions | 可选。镜像携带已固定版本函数和健康检查，`HA_EDGE_JWT_SECRET` 与签名材料相同。经内部网关访问 API |

每个数据库连接使用 `postgresql://角色:编码后的口令@恢复前缀-a:5432/postgres?sslmode=verify-full&sslrootcert=/tls/ca.crt&sslcert=/tls/client.crt&sslkey=/tls/client.key`。客户端镜像必须实际支持这些 TLS 参数。各角色使用独立的新地域客户端证书。在应用 Docker 主机预装证书，使用如下长格式只读绑定，每个文件独立一项。

```json
{"type":"bind","source":"/etc/supabase-recovery/rest/client.key","target":"/tls/client.key","read_only":true}
```

健康检查必须使用镜像内可运行的 CMD 或 CMD-SHELL，验证真实上游、应用版本和身份，禁止固定成功。脚本核对 A 容器与原重建绑定、实际数据库系统标识、主库角色以及 authenticator 的 TLS 客户端证书连接。其他服务依赖镜像内的探针和授权程序的数据库与 S3 联合校验。

## 接管与中断

由授权程序调用 `python3 -I -B scripts/ha-region-apps.py start|inspect|stop --config /secure/apps.json`，通过标准输入提供本次请求。不要手工伪造挑战或通过应用命令替代源站隔离。首次 start 保存身份绑定，校验网络与主库后按需启动服务。重试不重建已有实例。inspect 逐一核对所属尝试、镜像、环境、健康状态、私网和实际端口。任何不一致都拒绝确认。stop 持久撤销尝试并仅停止归属匹配的容器，不删除数据。撤销后新建独立批次，不重用状态目录。入口切换、后台写服务、异地防写和持续选主由各自控制程序负责。

本地测试 `python3 -I -B scripts/test-ha-region-apps.py` 使用临时发布文件和模拟 Docker 引擎，覆盖部署、重入检查、身份异常、TLS 连接缺失及撤销。未进行实际容器和跨主机验收。

## 接管后切换应用连接

首次重建前启用 autoFailover，并让授权机以只读权限访问本项目的 etcd 选举记录。应用发布配置保留初始 A 地址。B、C 的服务器证书须分别支持各自的主机名，pgpass 需覆盖每个可能的上游。授权机复核选举键、任期、候选和创建修订后，使用同一份发布材料将 REST、Auth 和 Storage 的主机名换成新主，保留端口、凭据和 TLS 参数。Compose 按变更重建服务，复核容器身份、健康及新主上的 TLS 连接。旧写主不会自动重新加入。

本地 promoted 记录固定接管席位和选举修订。授权机重试只接受相同记录。对外恢复时只剩一台从库，若新主再次失效则停写。其他组件或站点外部客户端不得硬编码 A 的地址。独立基础备份机的专用复制连接仍需核对并更新，三席位 WAL 转存不依赖此连接。
