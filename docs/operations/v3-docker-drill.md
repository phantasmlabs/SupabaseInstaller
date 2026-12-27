# 独立 Docker 联合恢复演练

适用于已有 V3 联合恢复点和可信 Docker 管理机的项目。双节点集群保留两个投票者、一条登记的同步 TLS 流及原有接管限制。Docker 不加入集群。整个演练不会创建节点、Pod、生产桶对象、数据库标记或新备份。现有 [同集群演练](v3-joint-drill.md) 仍可独立使用。

## 执行边界

- 原服务器选择最新封存点，核对账本、写主及同步副本、业务证据、Manager 隔离恢复、加密凭据、函数及回退关联。任务完成前再次核对在线身份、Pod、容器、镜像、配置和封存包。原端使用现有私有仓库、控制面密钥、归档密钥与 Manager 主密钥。
- Docker 端通过仅回环的双向 TLS 1.3 通道接收 PostgreSQL 物理基备、WAL、sodium、比较参数、对象及必要元数据。原端不另发 JWT 密钥、S3 访问凭据、kubeconfig 或 Manager 密钥。物理备份本身含敏感业务数据和凭据。只在获准处理这些数据且启用磁盘保护的可信管理机执行。禁止保存通信内容。容器目录使用 tmpfs，禁用容器日志和交换，宿主操作系统及虚拟机仍须防护内存转储和交换文件。
- PostgreSQL 在无网络容器内只用 Unix 套接字，恢复到目标时间后保持暂停只读。业务 SQL 从双方分别审阅的文件生成。原端确认业务、会话、Storage 目录及可选 Realtime 事件一致后才传输对象。独立 MinIO 与客户端只共享无外网的回环网络，使用一次性凭据。空版本桶、条件写入、分块读回和完整版本集合均须通过。不会运行用户函数。
- 执行器删除本次按完整容器 ID 与随机标签绑定的容器，复核已清理后才签名。原端验证签名、随机挑战、操作号、项目、时间点、镜像、对象与业务证据。报告仅在源端私有仓库生成。断连、清理失败、并发变更、缺失依赖或目标超时均不产生可授权的新报告。中断后检查专用标签 `io.supabase-installer.isolated-drill` 与原端历史，不要批量清理容器或改写历史记录。

## 准备

1. 先按[联合备份流程](v3-joint-recovery.md)核清原仓库和登记历史。缺少回执不能直接新建仓库代替历史证明。首次基备会写入原数据库身份标记，联合封存会短暂阻塞写入。未安排相应业务窗口时只使用已有合格恢复点。即使对象数为零也要求源桶支持版本控制。新建联合点会先检查源桶及对象版本。首次登记前应单独确认复制规则、Manager 文件权限及原始凭据。
2. 源端联合策略沿用 `profile`、实际原库和私有路径，省略 `restore`。双方保留相同的已批准业务 SQL 文件与 SHA-256。文件须返回[业务和会话证据](v3-joint-drill.md)，不要伪造确认时间。已经有同集群恢复策略时，另备专用配置文件，勿修改运行中的策略。
3. 两端使用相同版本的工具、支持 TLS 1.3 的 Python 和 OpenSSL。Docker 端使用本机 Unix socket 的 `desktop-linux` 或 `default` 上下文。提前缓存 [IMAGES 中的三个固定摘要](../../scripts/k3s/v3_docker_runtime.py)，禁用运行时拉取。旧恢复点仍严格使用 PostgreSQL 17.6.1.156。若项目按已审核的版本对回退到了 17.6.1.136，须重新封存联合点，在本机配置的 `docker` 对象中显式指定 `"runtimePostgres":"supabase/postgres:17.6.1.136"`，并按发行清单预先缓存对应索引。源库、受保护的归档、恢复点、签名报告和本机许可版本必须一致。PostgreSQL 平台须匹配源库运行架构。核对源端实际镜像 ID 与固定索引或对应平台摘要。按基备解压大小、压缩包、WAL 和对象总量分别核算内存。两个恢复阶段依次运行，配置上限按单个主容器计，另留客户端和宿主可用内存。模拟运行的 RTO 不代表独立物理服务器的恢复时间。
4. 各端使用不同的专用短期自签名证书和私钥。源端证书的 DNS SAN 须含 `sbi-drill-source`。只交换公有证书，通过受信渠道独立核对对端 DER 编码的 SHA-256。每个私有目录 0700，每个配置文件、证书和密钥 0600，属运行用户所有，不经过链接。示例在各自全新的私有目录内生成，执行器将角色改为 `worker`。

```sh
umask 077
ROLE=source
openssl req -x509 -newkey rsa:3072 -nodes -days 1 -subj "/CN=sbi-drill-$ROLE" \
  -addext "subjectAltName=DNS:sbi-drill-$ROLE" -keyout own.key -out own.crt
openssl x509 -in own.crt -outform DER | openssl dgst -sha256
```

5. 通过获准的本机 SSH 转发将管理机回环端口连接到源端回环端口，不开放公网。源端一次仅接收一个连接，启动后等待 180 秒。两侧配置示例如下，端口和指标按实际批准值填写。执行器的 `identity`、`point` 和 `sha256` 分别取自原始可信封存记录的项目身份、点编号和密文摘要。

```json
{
  "state": "/srv/state",
  "repo": "/srv/repository",
  "kubeconfig": "/secure/kubeconfig",
  "profile": "/secure/joint.json",
  "limits": {"rpoSeconds": 300, "rtoSeconds": 3600},
  "channel": {"port": 18443, "certificate": "/secure/own.crt", "key": "/secure/own.key",
              "peer": "/secure/worker.crt", "peerSHA256": "<worker DER SHA-256>"}
}
```

```json
{
  "identity": {"operation": "<operation>", "cluster": "<cluster UID>", "namespace": "<namespace>",
               "namespaceUID": "<namespace UID>", "name": "<project>", "keysUID": "<database keys UID>"},
  "point": "<point ID>", "sha256": "<bundle SHA-256>", "platform": "linux/amd64",
  "references": "/secure/business.sql", "references_sha256": "<approved SQL SHA-256>",
  "docker": {"context": "desktop-linux", "memoryMiB": 2048},
  "channel": {"port": 18443, "certificate": "/secure/own.crt", "key": "/secure/own.key",
              "peer": "/secure/source.crt", "peerSHA256": "<source DER SHA-256>"}
}
```

## 运行与验收

首次登记前，在联合策略中显式填写 `"docker_platform": "linux/amd64"` 或 `"linux/arm64"`，与实际写主及本机恢复镜像一致。省略 `restore` 并提供经审核的业务查询。创建单独的私有检查配置，只包含与源端完全相同的 `state`、`repo`、`kubeconfig` 和 `profile` 四项。

```sh
python3 -IB scripts/k3s/v3.py docker-drill check --config /secure/check.json
```

检查只读核对拓扑、镜像、在线 Manager、业务证据和 Storage 版本读取能力。成功返回 `sourceEligible=true`、`authorized=false`，不会登记、备份、监听或授权升级。创建联合点时再次核对。离线 `joint pack` 使用对应的 `--docker-platform`，仍要求写入已排空。已有封存点和原策略继续受演练时的镜像校验保护。

若离线导入仅把官方 OCI 清单改为 Docker Schema 2，须在写主所在节点执行。源端从本机 K3s CRI 验证容器、Pod UID、镜像和配置，读取原始清单。双方复算实际摘要并按固定字段和媒体类型重建 OCI，要求结果逐字节匹配发行清单锁定的平台摘要。配置、层顺序、压缩层摘要、大小或格式异常均停止。无需重拉、重标记或重启生产容器。

```sh
# 在源端启动一次
python3 -IB scripts/k3s/v3.py docker-drill serve --config /secure/server.json
# 在 Docker 管理机连接一次
python3 -IB scripts/k3s/v3.py docker-drill worker --config /secure/worker.json
```

检查两端退出码及源端 `repo/drills/<operation>/report.json`。要求 `backend=docker-v1`、`status=VERIFIED`、`withinObjectives=true`。在 [Installer 预检配置](installer-upgrade.md) 的 `recovery` 中增加 `dockerPeerSHA256`，使用独立固定的执行器证书 DER 指纹。保留原始报告、报告摘要、验证时间、目标摘要、数据库回执和原加密包。报告与恢复目标均须在 24 小时内。签名不能替代其余校验。

## 本机功能验证

从仓库根目录使用独立临时目录执行。仅合成 K3s 响应、源端对象和业务记录。实际运行 PostgreSQL 物理备份和恢复、Manager 加密与隔离恢复、双向 TLS、MinIO 版本读回和签名复验。无需生产凭据。

```sh
work=$(mktemp -d)
go build -o "$work/manager" ./apps/manager/cmd/manager
SBI_JOINT_MANAGER="$work/manager" SBI_DOCKER_CONTEXT=desktop-linux python3 -B scripts/k3s/v3_docker_smoke.py
```
