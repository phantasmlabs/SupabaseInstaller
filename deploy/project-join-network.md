# Manager 入群私网规则

入口在 Project Overview → Add Server。预览完成 SSH 身份、主机、容量和路由检查后，列出入群时要补的私网规则。预览不写云资源。只有可由本次计划覆盖的 TCP 超时能进入确认页。提交后复查目标、集群成员、VPC 和安全组绑定，补齐后回读。实际安装前仍需通过 TCP 检查。

## 部署

入群服务从 systemd 读取配置。默认不启用云端写入。普通 SSH 或未纳管主机仍要求端口可达。阿里云适配器使用现有 SBI_REGION、SBI_RAM_ROLE 和独立 CLI 配置 sbi-join-net。

在 sbi-project-servers.service 的环境文件或 drop-in 中配置以下变量。用实际资源标识替换示例值。

```ini
[Service]
Environment=SBI_JOIN_ALIYUN_RESOURCE_GROUP=rg-example
Environment=SBI_JOIN_ALIYUN_GROUPS=i-one:sg-one,i-two:sg-two
```

只设置资源组时按 ECS 的私网 IP 与绑定关系发现专用组。额外指定实例与组时会检查资源组成员是否与清单一致。仅支持同一 VPC，每台机器仅有一个纳管的独占组，可以保留原业务组。当前单次发现最多 50 个组。不能自动创建、移动或绑定安全组。不要把其他业务资源放进授予规则写权限的资源组。

所需查询为 ecs:DescribeInstances、ecs:DescribeSecurityGroups、ecs:DescribeSecurityGroupAttribute。写入只调用 ecs:AuthorizeSecurityGroup。授权范围必须限定到项目专用组和获准的来源。不得将组级策略改绑到账号级。阿里云返回 Forbidden.RAM 时停止入群。已生效的部分规则保留，重新预览计算剩余差异。删除、出方向修改及调整业务组均不在本流程。

## 网络假设

针对默认 Flannel VXLAN 和 metrics-server。新节点到现有控制节点使用 TCP 6443，控制节点间使用 TCP 2379–2380，节点间使用 UDP 8472，控制节点到 kubelet 使用 TCP 10250。只添加对端 IPv4 /32，优先级 100。不自动处理主机防火墙、出方向拒绝或其他 CNI。规则回读不能代替真实跨节点通信。

## 验证边界

本轮在 TestServer 实测资源组发现、绑定检查、规则读取、无差异执行和来自待加入节点的 TCP 连接。真实规则由控制台写入。实例角色的新增规则调用仍返回 Forbidden.RAM，不能据此宣称新节点可全自动开通。不要通过删除现有规则测试权限。
