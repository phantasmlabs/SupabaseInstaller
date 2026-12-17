# V2 P2 · 在线增加 K3s 应用节点

## 先选择是否移动数据

|现有环境|执行路径|业务影响|
|---|---|---|
|已部署 P1 的 PostgREST 和 Functions，继续用原数据库和对象存储|下文的 evolve|保持 Service、数据库和凭据引用，滚动替换 Pod。长连接仍可能中断|
|Compose 单机，需要把写库和本地对象迁往隔离环境|[数据迁移](k3s-migration.md)|站点需提供隔离和切流适配器。对象预复制可在线，最终数据库复制与写权限交接需要停写窗口|
|仅增加 K3s 工作机或控制节点|[加入节点](k3s.md)|加入不自动增加应用副本，不会创建 PostgreSQL 备库|

应用扩展不购买主机、不移除节点、不更改入口域名或操作数据库。三台应用机器不代表数据库或控制面已经高可用。继续使用独立数据库仲裁、隔离及恢复流程。选择符合可用性要求的故障域。

## 从一个副本扩至两个，再扩至三个

使用 K3s 1.30+，需要开启拓扑分布的 matchLabelKeys 和 preStop sleep 支持。先从 P1 安装一台 server，在专用命名空间部署应用。逐台通过 join-agent 或 join-server 接入机器。所有候选机都应已离线导入应用镜像，能访问数据库和所需的网络端点。检查 Pod 与 Service 网段、数据库访问策略、CPU 和内存余量。仅选择 Ready、未禁止调度、无阻止调度污点且主机名各异的 Linux 节点。优先新增可用区和工作节点，后续扩展保留已选节点。

本例为 Bash。每个变更使用一个独立的本地私密状态目录，父目录必须已存在。使用同一个受信管理端，保持操作串行。kubeconfig 需要读取命名空间、节点、Service、Pod、Deployment 和滚动状态，并可 patch 指定 Deployment。预算是扣除其他服务、维护、源站及预留连接后**可用于此应用的连接总额**，按两代同时在线、每副本一个额外监听连接预留。池为 8 时两节点需至少 36，三节点需至少 54。此校验不从数据库读取实时负载。

```bash
umask 077
mkdir -p "$HOME/shop-ops"
evolve=(./scripts/install-supabase-node.sh k3s evolve)
app=(--kubeconfig /etc/rancher/k3s/k3s.yaml --namespace shop-private --name shop)
two=(--state "$HOME/shop-ops/to-two")
three=(--state "$HOME/shop-ops/to-three")
"${evolve[@]}" plan "${app[@]}" "${two[@]}" --target 2 --budget 60
# 核对节点、控制面、预算与可用区后执行
"${evolve[@]}" apply "${app[@]}" "${two[@]}"
# 第三台加入、应用镜像和数据库权限准备好后
"${evolve[@]}" plan "${app[@]}" "${three[@]}" --target 3 --budget 60
"${evolve[@]}" apply "${app[@]}" "${three[@]}"
```

plan 只写本地检查点。apply 复查节点 UID、控制面成员、命名空间、Service、Deployment、原始调度策略与池。每次 patch 使用 UID 和 resourceVersion 条件，按 REST、Functions 顺序滚动，保持 maxUnavailable=0，并逐项等待。新 Pod 终止前等待 5 秒供网络路由更新。最终检查每台选定节点各有一个就绪的 REST 和 Functions Pod。原先没有退出等待的 P1 Pod 在首次替换时仍使用原策略。

## 恢复、回退与后续发布

```bash
"${evolve[@]}" status "${app[@]}" "${three[@]}"
# 仅在进行中的进程已退出后续跑
"${evolve[@]}" resume "${app[@]}" "${three[@]}"
# 显式撤销最近一次扩展，恢复两副本和原调度约束
"${evolve[@]}" rollback "${app[@]}" "${three[@]}"
```

- status 只读最后一次持久化状态。planned 表示未执行，使用 apply。expanding 期间意外退出可 resume。普通执行失败会尝试逆序恢复原配置。reverting 表示回退尚未完成，排除故障后 resume 继续回退。expanded、reverted 分别代表扩展和恢复已结束。
- 不要并发运行发布、扩展、迁移或外部副本控制器。本地目录锁不覆盖其他管理端。发现资源被替换或第三方变更时拒绝覆盖。先核对现场再处理，禁止通过编辑检查点强行恢复。业务检查应另行确认，集群健康检查不能证明业务无损。
- 回退按变更倒序执行，只还原受管调度字段和副本数。已发布新版本时不允许用旧检查点覆盖新工作负载。先按发布手册恢复原版并检查绑定。后续 P1 deploy/rollback 需显式指定当前两个副本数和原池大小。发布会保留现有拓扑约束，版本摘要仍对应 P1 应用输入，不作为拓扑回退凭据。
- 主机中途不可达时，固定节点约束可能阻止新 Pod 调度。此阶段不自动改选其他节点，也不允许降级仲裁来绕开校验。
