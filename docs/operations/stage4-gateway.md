# K3s 受管网关与用户函数限制

默认入口继续使用 Nginx。安装或更新 Installer 不会切流。带独立见证、已启用自动接管的标准 mixed 项目可在 **Actions → Envoy gateway** 逐步切换。外置 TLS、未登记网关和纯双节点项目保持现状。

## 网关

按发行清单准备离线快照后执行 `python3 -B scripts/k3s/supabase_sql.py`。该命令调用 `official-template -assets -envoy`，校验发行版本、快照及三份官方 YAML 转换后的规范 JSON 摘要。只接受已审阅的 self-hosted/v0.8.7。冲突时停止，保留原缓存。旧离线包缺少该资产时，原网关可继续工作，候选不可用。

带见证的标准 mixed 部署可在受保护的节点环境加载本项目 join.env 的 SBI_JOIN_* 变量，运行 `python3 -IB /opt/sbi/scripts/k3s/standard_envoy.py --audit`。该只读操作要求项目、拓扑、见证、同步复制和自动接管一致，并比对两个网关的部署、证书与配置。输出含契约、资源版本和候选摘要，隐藏所有密钥。未托管的入口不适用。只有已核验的匿名精确 GET 路径才使用原本机缓存代理。系统 BGSGS 使用独立服务，禁止内部接口。不会镜像或重试业务写入。TUS 创建请求的返回地址保留原外部域名及 /storage/v1 前缀。旧 Nginx 配置在 Installer 升级时保持原样。

确认审阅结果后，可在同一环境运行 `python3 -IB /opt/sbi/scripts/k3s/standard_envoy.py --render "$AUDIT_SHA256" --output "$NEW_DIRECTORY"`。指定私有 0700 父目录中的新绝对路径。入口生成两份配置和 receipt.json，不切换流量。配置包含 API 鉴权材料，仅用 0600 权限保存，禁止放入发布包、日志或 Git。隔离验证时把对应文件只读挂载到候选 Envoy，另行提供匹配的 /cfg/tls.crt、/cfg/tls.key 和所需的本地缓存代理。缺少回执、摘要变化、证书异常、额外 Nginx 指令或映射规则不一致时停止。

1. **Inspect gateway** 核对当前版本、候选、见证、控制器、两台主机、三处 HAProxy、证书和回退镜像。旧离线包只有标签时，使用本项目原始安装清单中独立确认的 workloads.tar 摘要，在对应节点运行 `python3 -IB /opt/sbi/scripts/k3s/runtime_catalog.py --workloads-sha256 "$WORKLOADS_SHA256"`。不能从待核实文件临时取值。缺失原包或镜像不符时停止。
2. **Stage official Envoy** 使用默认预算。**Stage gateway settings** 可改 Functions 总超时（410–3600 秒）与空闲超时（至少 160 秒，且不超过总超时）。两者均在原主机验证不可变配置和 TLS 文件，保留原入口。下游的 Worker 限制和更短的外部网关预算仍须独立核对。
3. **Switch to staged Envoy** 需重新预览并确认。逐台从入口移除目标，平滑重载并核对前端状态。现有连接未排空时恢复原转发。使用原内网端口 18443，校验证书、允许与拒绝的请求及后端健康后，才处理下一台。
4. **Roll back gateway** 回到上一版本，或撤销已确认的中断步骤。**Restore original Nginx** 恢复原始配置。遇到未确认的写入、其他修订或控制器任期变化时停止，保留回执并核对现场。不要直接重建 Deployment、ConfigMap、Secret 或覆盖账本。

先在隔离域名并行验证。生产切流前需逐轮满足成功吞吐 ≥ 95%、P95 ≤ 110%、无新增错误且满足内存预算，另需验证实际系统函数和项目缓存。若试点异常，停止向候选分配新连接、排空后恢复原入口，复查允许与拒绝的请求、WebSocket 和写入次数。保留旧证书、配置、镜像和 DNS/VIP，不回退数据库。

## Manager → Configuration → Functions

在已授权的 V3 独立应用项目上，绑定的项目 Worker 需要 runtimeWrite、functionWrite、functions 角色以及读取该项目 Pod 和管理函数 ConfigMap 的既有权限。部署 v3_worker_limits.py 和配套模块。核对真实网关链和节点资源后才在该 Worker 的私有配置中设置预算。下面的示例只对应本地验证环境。

```json
{"workerBudget":{"parallelism":1,"totalMs":410000,"idleMs":160000}}
```

未配置预算时隐藏编辑项。生命周期 1000 到 3600000 ms，必须短于整条链上最短的总超时和空闲超时。受管 Envoy 的默认预算分别为 410 秒和 160 秒。每 Worker 内存 16 到 4096 MB，并发数乘以单 Worker 内存加 96 MiB 预留不得超过 Pod 中函数容器的内存限制，未设限制时按请求量计算。单独保存限制，避免同时修改 JWT 或变量。清空字段恢复原集群默认 60000 ms 和 150 MB，全部清空恢复原启动参数。系统函数不参与。

更改生成新的不可变 ConfigMap，按 Deployment UID、资源版本和配置修订号更新。保留用户源码和函数回退指针。等待每个副本就绪且参数、镜像、资源、环境和挂载一致。若冲突或一直未生效，停止后续变更并核对修订、Pod 与来源。正常回退时基于最新已生效修订重新保存原值。

## 本机验证记录

本机旧临时节点已清理，复用缓存镜像在独立 Docker 网络建立两个 K3s 节点。运行入口为 `cd scripts/k3s && python3 -B stage4_smoke.py`，仅限一次性实验环境。使用真实 Supabase 和 MinIO。旧 HS256、用户令牌优先级、匿名和服务角色、无效密钥、ES256 函数与 publishable/secret 映射、JWKS、OAuth 跳转、RLS、签名对象、HTTP 分块上传、管理接口拒绝和单次写入通过。另用缓存代理用例验证用户与响应隔离。函数 90000 ms、144 MB、并发 1 重启后保留，非法输入与旧修订被拒绝。一次滚动更新后即时回读未通过，稳定后两次通过，脚本限时等待每个 Pod 核对成功。

同机 ARM64、相同 TLS、数据和单连接复用，每网关 1 CPU、96 MiB，预热 5 次，每轮 60 次匿名 REST 读取。表中 CPU 和内存为轮后 Docker 采样，不能推算峰值。

| 网关 | 轮次 | 成功请求/秒 | P95 ms | P99 ms | CPU % | 内存 MiB | 错误 |
|---|---:|---:|---:|---:|---:|---:|---:|
| nginx:alpine | 1 | 223.87 | 9.687 | 25.965 | 0 | 11.86 | 0 |
| Envoy v1.39.6 | 1 | 187.01 | 11.795 | 60.067 | 0.12 | 31.39 | 0 |
| Nginx | 2 | 153.35 | 16.698 | 86.529 | 0 | 11.86 | 0 |
| Envoy | 2 | 229.91 | 7.623 | 20.683 | 0.62 | 31.68 | 0 |
| Nginx | 3 | 333.95 | 4.822 | 5.605 | 0 | 11.86 | 0 |
| Envoy | 3 | 436.38 | 3.697 | 4.182 | 0.10 | 31.68 | 0 |

进程 RSS 抽样为 Nginx 7340 和 7744 KiB，Envoy 63224 KiB。WebSocket 握手与重连均返回 101。重启到重连及 REST 检查完成分别约 1.02 和 0.97 秒，含固定等待和客户端启动。第一轮 Envoy 吞吐约为对照的 84%，P95 增加约 22%，未达到切换门槛。未做长时间保活、生产 BGSGS、TUS 或共享缓存实流量切换。
