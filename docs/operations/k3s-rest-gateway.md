# V3 REST 入口按请求分流

适用于本机 Nginx、K3s 和单个已绑定项目。主机需要 systemd、Node.js、Python 3 和 K3s 管理命令。网关只监听回环，保留 Nginx 的认证、跨域与路径重写。只切换 /rest/v1/，不改变数据库连接目标、同步提交、JWT 和 RLS，不缓存业务响应，不重试写请求。商城实验的商品版本校验和备库读取仅属于测试适配器。

## 部署

在绑定主机备份当前站点配置到 root 私有目录。进入安装器 scripts/k3s 目录，以 root 执行下列命令。REST_IP 填当前站点已使用的 REST Service ClusterIP。先检查预览，再执行最后一条。

```sh
: "${REST_IP:?set REST_IP}"
python3 -IB rest_install.py
systemctl is-active sbi-rest-gateway sbi-rest-gateway-token.timer
cat /run/sbi-rest-gateway/stats.json
python3 -B rest_ingress.py --upstream "$REST_IP:3000" --port 18762
python3 -B rest_ingress.py --upstream "$REST_IP:3000" --port 18762 --apply
```

确认所有预期副本 ready、统计时间持续刷新且无探测错误。站点必须匹配现有 V3 鉴权模板并使用 HTTP/1.1。安装器固定项目、Service UID 和连接池大小，绑定变化时拒绝覆盖。更新程序前先回退流量，再重新安装并重启 sbi-rest-gateway。运行身份只能获取项目 REST Service 和列出项目命名空间内的 EndpointSlice。

每个就绪副本的请求上限随成功响应逐步恢复到 PGRST_DB_POOL。全局最多排队 96 个请求，等待最多 1200 毫秒。上线后验证未认证请求、错误 JWT、合法用户读写和跨用户隔离。核对 dispatched、各副本 sent、expired、transportErrors 和 upstream504。发现错误或持续性能下降时执行以下回退，观察旧连接排空后再停用服务。

```sh
cd /usr/local/lib/sbi/rest-gateway
python3 -B rest_ingress.py --upstream "$REST_IP:3000" --port 18762 --rollback
nginx -t
```

回退只移除本工具管理的上游、连接复用和分流指令，保留原有重试策略和其他路由。发现配置漂移时停止自动修改，先核对现有配置与备份。

## 降低主机巡检开销

将 compute_reads.py 与 compute.py、project_worker.py 一起打包。项目 HPA 常驻进程支持标准 /etc/rancher/k3s/k3s.yaml 的本机客户端证书。只读 V3 视图仅使用 /run/credentials/sbi-view.service/view 中自己的令牌。两个进程不共享凭证。自定义集群、非本地地址、不支持的凭据格式、无 PyYAML 或无法建立受验证的连接时仍走 kubectl。

每个线程复用独立的 HTTPS 连接。每次查询都读取当前 API 数据。配置文件被替换时重建连接，API 拒绝、连接中断或清单分页时改由原命令重新读取。不复用旧响应，不改变预算账本、身份检查、扩缩容规则或数据库写入。发布前备份对应程序，逐项重启 sbi-project-ess 和 sbi-view，检查原有禁购参数、控制器决策、视图快照时间和服务数。回退时还原各自原程序并重启，不需要修改 HPA 或回滚数据库。

排查 CPU 时优先结合 shop_cpu_profile.py 的 service_pct 字段计算控制器整体开销。Linux cgroup v2 的服务计数涵盖已退出的子进程，能捕捉逐次启动 kubectl 的消耗。该字段与按进程统计的 cpu_pct 重叠，不能相加。整机 busy_pct 使用全核为 100% 的口径。

## 按整机 CPU 分流（可选）

首次安装可使用 `python3 -IB rest_install.py --offload-node "$ANCHOR_NODE"`，节点参数取项目主机的 Kubernetes 节点名。已有实例需先按上文回退到 Service，再重新安装、重启 sbi-rest-gateway 并检查健康状态，最后切回网关。普通安装不自动开启采样。重新安装不会清除已经启用的配置。

独立的 sbi-rest-gateway-cpu.timer 每 10 秒通过单条本机 HTTPS 连接，只用三个固定的 GET 请求查询项目 EndpointSlice、节点容量和 metrics-server 的节点用量。它只写入参与分流的节点名、CPU 百分比和最早测量时间，文件为 /run/sbi-rest-gateway-cpu/node-cpu.json。独立采样进程使用主机现有 K3s 管理证书（身份本身具有管理权限，程序只发只读请求），网关本身不获得额外的 Kubernetes 凭据或权限。若希望停用采样，可执行 `systemctl disable --now sbi-rest-gateway-cpu.timer`，旧读数在采样时间后 30 秒失效。

当最热节点 CPU 至少 85%、最空闲节点低于 80%，且两者相差至少 15 个百分点时，降低热节点的在途上限。以每副本 4 个槽位为例，相差 15 至不足 30 个百分点时保留 3 个，相差至少 30 个百分点时保留 2 个。不会扩大任何副本的数据库连接预算。采样缺失、过期、对端退避或等待过长时退回原调度。通过 stats.json 的 cpuPolicy 和 pods[].sent 观察策略与分流，cpuPolicy 为空也可能是负载未达阈值。
