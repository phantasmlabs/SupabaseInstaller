# P1 节点接入和只读探测验收

2026-12-13 · [设计](2026-12-12-supabase-deployment-modes-ha-dr-design.md) · [路线图](../plans/2026-12-12-supabase-deployment-modes-ha-dr-roadmap.md) · [操作手册](../../operations/managed-nodes.md)

> 本页记录首轮只读接入验收。后续新增的可选项目管理能力见[远端单机项目验证](2026-12-13-node-runtime-validation.md)。

**验收范围为节点身份、心跳、资源与端口。** 同一台开发机上的两个 Agent 可以独立完成注册、双向认证、轮换和断连验证。尚未验收独立 Ubuntu 故障域、远端项目调度和数据库容灾。现有 Server 创建、变更和删除继续走本机。

## 可复跑检查

在仓库根目录运行。Go 网络测试使用本机临时回环端口。安装脚本测试会模拟宿主机和容器操作，Manager 安装测试还使用 Docker Compose CLI 校验配置。

```sh
go test -race ./...
go vet -tags=integration ./...
go build ./...
bash scripts/test-install-supabase-manager.sh
bash scripts/test-install-supabase-node.sh
bash scripts/test-acceptance-cleanup.sh
```

| 验证 | 已通过的行为 |
| --- | --- |
| [安装兼容](../../../scripts/test-install-supabase-manager.sh) | 新装默认单机，旧版环境缺键按单机处理，升级保留原模式，切换需显式覆盖。拒绝重复与未知模式。单机节点 API 返回 404 |
| [注册事务](../../../apps/manager/internal/store/nodes_test.go) | 多连接并发领取只有一次成功。验证过期释放、地址和指纹唯一性、代次冲突、凭据加密、撤销和数据库重开 |
| [管理员 API](../../../apps/manager/internal/httpapi/nodes_test.go) | 管理操作要求会话、同源和 CSRF 校验。注册拒绝错误指纹、签名、令牌和重放。列表不返回凭据。失联节点不影响本机资源和项目创建、读取 |
| [节点进程](../../../apps/provisioner/internal/nodeagent/agent_test.go) | HTTPS 校验私有 CA，拒绝明文、重定向与不可信入口。验证状态文件权限、注册失败不覆盖当前密钥、宿主机进程占用与 Docker 发布端口检查 |
| [节点通信](../../../apps/manager/internal/nodes/service_test.go) | 真实回环双向 TLS 覆盖错误证书、错节点、错代次、断连、静默握手释放、撤销时迟到的响应。10 台阻塞节点不能占用在线轮询配额。两份测试项目分别绑定两个节点，均可预留 8100 |
| [节点安装脚本](../../../scripts/test-install-supabase-node.sh) | 邀请只从标准输入传递。准备和注册容器无 Docker Socket。保留已有项目目录，拒绝替换其他安装的容器。加入、凭据自检和进程启动失败均返回错误 |

## 隔离环境验收

本次使用临时脚本在 Docker 内部网络启动三个 Linux arm64 容器。管理端运行工作区编译的 Manager、本机 Provisioner 和临时 HTTPS 代理，另外两个容器分别运行节点 A、B。节点使用独立密钥与私网地址。没有映射宿主机端口，也没有挂载宿主机 Docker Socket。主机资源来自容器内 Linux，Docker 端口发布信息由临时 Unix Socket 上的测试服务返回。

1. A、B 完成 HTTPS 注册和双向 TLS 心跳。两个节点的磁盘统计均有效，端口 8100 可用，模拟 Docker 发布的 8101 不可用。
2. 重启 Manager，沿用临时 SQLite 数据与主密钥，原会话和 B 的凭据仍能工作。
3. 停止 A，查询 A 资源返回 503，B 心跳、本机资源和项目列表继续成功。
4. 为 B 签发第 2 代邀请，旧代立即失效。重新注册并启动后，新代的心跳、资源和端口检查成功。撤销后心跳返回 503。
5. 再次编译并复跑上述流程，增加进程实际监听后的就绪标记检查。所有临时容器和网络已清理。

另在本机临时 HTTPS 代理与真实 Manager 会话上验证[管理员工具](../../../scripts/manage-supabase-nodes.py)，涵盖登录、邀请、查看、轮换、撤销和退出。密码来自隔离测试夹具。

下一项验收是在独立 Ubuntu 主机上验证真实 Docker Engine、宿主机网络、安装升级、故障隔离和远端项目调度。当前仍禁止将已有项目或新建项目写入远端节点。
