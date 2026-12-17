# P1 远端单机项目验证

2026-12-13 · [操作手册](../../operations/managed-nodes.md) · [路线图](../plans/2026-12-12-supabase-deployment-modes-ha-dr-roadmap.md) · [前一轮节点接入验证](2026-12-13-node-enrollment-validation.md)

**当前验证到一个 Manager 将两个单机项目分别交给两个 Agent。** 项目只在其所属节点执行。普通创建入口和原有单机项目继续使用本机。远端节点需要显式启用 `--runtime`。单个项目仍只有一份运行环境，本轮没有验证数据库复制、故障切换、恢复时间或吞吐上限。

## 复跑

在仓库根目录运行 `make test-node-routing`。它会执行节点安装脚本的模拟测试、管理员 CLI 测试和双节点项目测试。需要 Go、Bash、Python 3 和本机回环监听权限，无需真实 Docker Socket。`make integration` 已包含该目标，随后还会运行原有集成测试。

以下命令可分别检查竞态、构建和兼容性。Manager 安装脚本测试还需要 Docker Compose CLI。

```sh
go test -race ./...
go test -tags=integration -race -count=2 -run '^TestRemoteProjectRouting$' ./apps/manager/internal/httpapi
go vet -tags=integration ./...
go build ./...
bash scripts/test-install-supabase-manager.sh
bash scripts/test-acceptance-cleanup.sh
npm run test --workspace apps/web -- --run
```

本轮上述命令均通过。Go 竞态测试覆盖 41 个含测试的包，前端 41 个测试文件共 405 项通过。节点命令行 6 个用例通过。Manager 和 Provisioner 均已交叉编译为 Linux arm64。隔离的 Linux arm64 容器禁用外部网络、只读挂载模板与示例，未挂载 Docker Socket。节点启动检查、项目归属测试及两次双节点路由测试通过。

## 测试边界

[双节点用例](../../../apps/manager/internal/httpapi/remote_integration_test.go) 使用 Manager 的真实 HTTP 路由、管理员会话、CSRF、SQLite、任务队列和 Provisioner 客户端。两个 Agent 使用独立密钥和真实双向 TLS 回环监听器。测试构建将两条指定私网地址映射到回环端口。生产构建不包含该映射。若远端请求误用本机 Provisioner，测试会直接失败。

[测试 Agent](../../../apps/provisioner/integration/agent.go) 使用真实的项目路由、文件系统、渲染器、运行时编排和函数版本目录。模板取自仓库内的 `self-hosted/v0.8.0`。主机探测、Docker 命令、容器健康、Nginx 和 GoTrue 上游使用测试替身。因此，同号端口分配验证的是 Manager 的节点隔离逻辑。测试没有在两台物理机上绑定端口、启动 Supabase 容器、签发证书或向真实 GoTrue 写入用户。

| 验证场景 | 已核实的结果 |
| --- | --- |
| [节点安装](../../../scripts/test-install-supabase-node.sh)与[启动检查](../../../apps/provisioner/internal/nodeagent/agent_test.go) | 默认只读，运行模式可显式启停。检查凭据时不创建工作区。拒绝错误令牌格式和对其他用户可读的令牌文件 |
| [命令行](../../../scripts/test-manage-supabase-nodes.py)和[示例](../../examples/node-standalone.json) | CLI 读取私有 JSON 文件，拒绝重复字段和物理目标。集成测试从同一份示例构造请求。错误代次及 HA 草稿无法创建项目 |
| 创建和运维 | A、B 分别创建单机项目，复用相同的逻辑 API 端口。节点列表只返回所属项目的 ID 和 slug。验证启停、重启、健康、Auth 用户列表、模板同步、TLS、函数 ZIP 上传、日志查询与清理、工作区清理及确认后删除 |
| 身份与故障 | A 支持托管 TLS，B 未启用，B 的证书请求不会发送到 A。A 处理完健康查询后、返回响应前轮换凭据，Manager 拒收旧响应和旧队列任务。关闭 A 后 B 仍可重启、更新配置、启用并发布 Functions、删除项目 |
| [目标快照](../../../apps/manager/internal/store/targets_test.go) | 升级保留已有心跳与操作归属。操作目标丢失、项目改名、节点代次变化均无法把旧命令重新路由。过期请求不能提交端口、配置、项目状态或删除记录 |
| 空盘与重试 | 首次部署成功的记录保存在 Manager，轮换凭据后仍保留。同一 Agent 身份切换至空工作区后，重试安装和删除均失败，原项目记录保留且未调用 Docker。换回原工作区后仍能正常重启、更新配置和发布函数 |
| [Agent 归属](../../../apps/provisioner/internal/server/node_test.go)与[失败处理](../../../apps/manager/internal/install/orchestrator_test.go) | 拒绝身份不一致、未认领目录、元数据丢失或目录替换。首次安装失败后可重试，删除后重启仍能拒绝旧请求。预检失败、失联或执行结果未知时避免推测性清理，回滚失败保留失败状态 |

故障用例还复现了一个配置发布问题。启用 Functions 后，已生效的开关曾未同步到项目记录，导致紧接着的上传返回 422。现由[同一事务](../../../apps/manager/internal/store/configuration.go)发布服务开关、站点和端口，[存储测试](../../../apps/manager/internal/store/store_test.go)覆盖提交前后的可见性。

## 待验收

1. 在独立 Ubuntu 主机上用旧数据升级管理端，接入两个有独立 Docker Engine 和 Nginx 的节点。核验本机项目的旧入口、密钥、数据与容器名称保持不变。
2. 在两端实际启动轻量 Supabase，各自使用相同宿主机端口。通过真实 DNS 和 HTTPS 验证 Studio、Auth、数据库凭据轮换、Functions、日志及上传。核对容器、挂载和项目目录归属。
3. 在 A 正执行任务时断开私网，持续在 B 和本机执行配置更新、重启和函数发布。恢复 A 后核对实际状态、凭据轮换、任务重试和重复删除。记录中断前已执行但未收到确认的操作。
4. 将上述结果与 P2 的备份、时间点恢复和异机恢复演练分开记录。通过路由测试不代表达到任何容灾指标。
