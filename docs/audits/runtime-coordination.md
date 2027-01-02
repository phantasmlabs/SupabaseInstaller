# V3 运行时维护与隔离计量验收

基线为 `a7680e9b`。使用本机 Docker Desktop、K3s v1.35.2+k3s1、独立内部网络、临时数据库卷及 MinIO。使用离线缓存，未访问生产项目。以下各组按功能分段验收，不能据此推断真实服务器断电或物理异机恢复已通过。

## 发布范围

发布只使用已有审阅清单中的兼容镜像对。PostgreSQL 17.6.1.136 和 17.6.1.156 同属 17.6，Auth 为 2.194.0 和 2.199.0，Storage 为 1.60.4 和 1.67.20，Realtime 为 2.102.3 和 2.120.3。升级、回退各自创建物理备份。回退逆序切换兼容镜像，不倒灌旧数据目录。升级期间有短暂中断。

- 单节点用真实 Unix 套接字和 K3s 运行升级、回退。第一版在回退时 REST 的 HPA 未恢复。确认只有本次暂停行为残留、UID 和其余配置一致后，用原始行为和当前资源版本恢复。三笔订单、应用配置、函数授权、会话、对象与 Realtime 检查通过。测试现已要求校验部署响应，不能将 blocked 计为成功。
- 同一项目演进为 Mixed 加独立见证。调用真实升级守卫，复验投票成员、见证心跳、一条 TLS 同步流和 WAL。升级后第四笔订单、回退后第五笔订单均在主备读回。REST、授权函数、源码、配置和两项 HPA 策略全部复原。未启动配对控制器或模拟自动切主。
- 三数据节点使用独立应用节点。首次演进的只读查询遇到 Docker 连接中断，演进自动取消。只读确认四个节点、原始绑定、账本和数据库身份一致，并重新预检后在原实验集群继续。通过临时 Unix 套接字执行六个 Deployment 的升级及逆序回退。两条同步流在各阶段通过校验，两个备库都读到回退后的三笔订单。原 Deployment 规格、用户函数、Secret、ConfigMap、两个 HPA 的 UID 和策略一致，Auth、Storage、Realtime 及 REST 检查通过。测试传输仅对明确的临时读取错误重试一次，禁止重放写入或忽略 API 冲突。

可在隔离实验机单独运行 `python3 -B scripts/k3s/project_services_smoke.py --topology single`、`--topology witness` 或 `--topology expanded`。原双节点补偿实验使用 `--topology pair`。独立 REST/Edge 更新与 HPA 协调由模拟 Kubernetes 回归测试覆盖。未验证已切主、读副本、已武装接管、原生三数据节点或没有初始演进绑定的现场升级，以上四组件升级保持阻断。

## 计量网络

五个本地节点启用 K3s NetworkPolicy，使用 REST 和 Functions 两条已有入口策略。两台不同主机上的 Envoy 通过同一 Service 接入。带测试网关标签的客户端能访问两个端口、完成鉴权订单，普通 Storage Pod 到两个端口均被拒绝。聚合 API 刚注册时一次返回 503，随后两次读到有效的空闲样本。原策略、函数和项目记录未变，数据库写入口及两条流复核通过。可用 `python3 -B scripts/k3s/demand_smoke.py --isolate` 单独复现。

完整六组隔离清单的规则重建、默认拒绝、策略替换和未知规则拒绝由单元测试覆盖，未在带有完整网关、见证、两个额外 Worker 的生产同构环境切流。安装器不替换既有入口，不自动修改业务上游。见[计量接入说明](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/cluster-observability.md)与[版本边界](../operations/official-template.md)。
