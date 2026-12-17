# V2 P4 · 阿里云 ECS 计算节点适配器

如使用阿里云托管伸缩组，请参阅 [ESS 计算节点](k3s-ess.md)。

本适配器只处理专用、可丢弃的 **K3s 工作节点**。已有主机、数据库、独立见证、控制节点和有状态工作负载保持独立生命周期。使用已有阿里云 CLI 配置，所有调用均经本地 `aliyun ecs` 进行。开发验证使用模拟云响应，未在真实账号创建或释放云资源。

## 准备

1. 在可信管理端安装 [阿里云 CLI](https://www.alibabacloud.com/help/en/cli/) 并配置专用 profile。隔离测试和生产账号，优先选择短期凭据。不要在策略中存放 AccessKey、令牌或私钥内容。运行期间不能将该 profile 改到另一个云账号。按 RAM 最小权限配置读权限 DescribeInstances、DescribeDisks、DescribeImages、DescribePrice 和写权限 RunInstances、StopInstance、DeleteInstance 及其依赖操作。限制地域、专用网络、镜像、规格和可管理实例范围。授权方必须能看见整个受管范围，否则空结果可能被误解为资源已消失。
2. 预建同地域的私有 vSwitch、安全组、密钥对及归属当前账号的 Linux 自定义镜像。镜像状态须为 Available，只有一份系统盘映射。支持一块 ESSD PL1 系统盘，大小为 20–2048 GiB 且不小于镜像。实例使用常规按量计费、单实例、无公网带宽、仅一个 RFC1918 IPv4 地址。预制镜像应支持 IMDSv2、SSH 公钥注入和按指定 HostName 初始化。不能携带旧的机器标识、SSH 主机密钥、控制面凭据、K3s 状态或客户数据。
3. 镜像内准备可信的 `/opt/sbi/scripts/install-supabase-node.sh`、`/opt/sbi/scripts/k3s/` 和 `/opt/sbi/offline`，权限仅允许管理员写入。参照[离线安装](k3s.md)准备同版本、同架构 K3s、应用镜像和启用的监控组件。镜像首次启动后应通过站点既有的安全注册机制为该主机生成独立 SSH 身份，证书须覆盖私网连接目标。管理端 known_hosts 预置信任的主机 CA 或已核实的主机公钥。不得关闭主机校验或把主机 CA 私钥写入镜像。
4. 管理端有到新节点的私网路由。限制 SSH 来源为可信管理端，root 仅允许密钥登录。按 [K3s 网络要求](https://docs.k3s.io/installation/requirements)配置集群内部通信。核对应用私网数据库访问、DNS 和证书，确保密钥文件只对授权执行用户可读。集群令牌从受保护的文件通过加入流程交付，不写入 ECS 参数或 UserData。

## 策略片段

如下仅示意 compute 配置中的两个对象，站点需按实际环境替换。此片段本身不授权购买或回收。

```json
{
  "ecs": {
    "profile": "sbi-private-workers",
    "region": "cn-hangzhou",
    "zone": "cn-hangzhou-i",
    "vSwitchId": "vsw-replace",
    "securityGroupId": "sg-replace",
    "imageId": "m-replace",
    "instanceType": "ecs.g7.large",
    "keyPairName": "sbi-workers",
    "systemDiskGiB": 40,
    "currency": "CNY",
    "maxHourlyCents": 115
  },
  "join": {
    "server": "https://10.0.0.11:6443",
    "tokenFile": "/secure/k3s-agent-token",
    "identityFile": "/secure/worker-key",
    "knownHosts": "/secure/worker-hosts",
    "digest": "替换为受信的64位小写十六进制包摘要"
  }
}
```

创建前通过 [DescribeImages](https://www.alibabacloud.com/help/en/ecs/developer-reference/api-ecs-2014-05-26-describeimages) 排除夹带数据盘的镜像，通过 [DescribePrice](https://www.alibabacloud.com/help/en/ecs/developer-reference/api-ecs-2014-05-26-describeprice) 按相同镜像、可用区、规格、盘型、盘容量及无公网带宽询价。取原价与成交价的较大值，向上取整到分。单台每小时上限按 CNY 或 USD 的百分之一计，示例为人民币 1.15 元。缺价、无效价格、币种不一致或超额均停止购买。该检查只约束购买前取得的报价。云账单仍可能受价格变化、镜像费用、快照、网络和保留资源等因素影响。另设云侧预算和告警。

## 重试与回收

- 管理端以 kube-system 命名空间 UID 标识集群。适配器通过 [DescribeInstances](https://www.alibabacloud.com/help/en/ecs/developer-reference/api-ecs-2014-05-26-describeinstances) 清点带 sbi-cluster 标签的实例，核对 sbi-operation、sbi-managed-by、主机名、地域、可用区、实例规格、镜像、计费类型、网络、密钥对和释放保护。遇到无本地记录、标签缺失、身份冲突或响应不完整，先核实实际资源。标签无法替代云端授权，需限制第三方修改归属标签和重新挂载数据盘。
- 每次 [RunInstances](https://www.alibabacloud.com/help/en/ecs/developer-reference/api-ecs-2014-05-26-runinstances) 使用已持久化操作号和集群 UID 派生的同一 ClientToken。响应丢失后先查询相同实例名，只有匹配原始归属才继续，未发现时按原令牌和原参数重试。已取得实例 ID 后应按该 ID 轮询，禁止换操作号绕开等待。Pending 与 Running 都不代表节点已完成加入。
- 排空检查及其记录由计算节点控制器负责。适配器只处理已绑定的实例 ID。每次变更前查询归属及 [DescribeDisks](https://www.alibabacloud.com/help/en/ecs/developer-reference/api-ecs-2014-05-26-describedisks)，只允许一块按预期随实例释放的系统盘。对运行中的节点执行[正常停机](https://www.alibabacloud.com/help/en/ecs/developer-reference/api-ecs-2014-05-26-stopinstance)，进入 Stopped 后重新核验，再[非强制释放](https://www.alibabacloud.com/help/en/ecs/developer-reference/api-ecs-2014-05-26-deleteinstance)。不清除释放保护，不主动删除数据盘。停机采用 KeepCharging，停止后仍计费，应继续轮询直至确认实例消失。
- 遇到 API 超时、配额或权限错误时保留原检查点，通过同一账号、同一地域核对云端状态。不要删除日志、手动修改管理标签或用新策略覆盖未决操作。若盘、IP、标签、归属异常，应保持隔离、人工核对实际资产和账单后再恢复。

本地回归命令为 `python3 -B scripts/k3s/test_ecs.py`。模拟覆盖报价与币种、模糊响应、标签和盘归属、幂等重试、非强制释放与 CLI 错误脱敏。

## 资源模板

在包含 anchor 的策略中保留原 ecs 作为 default。可在同一级增加 ecsTemplates 对象，以 1 至 12 个 Kubernetes 标签名为键，每个值均为完整的 ecs 配置。不得使用 default 作为键。所有模板共用同一 profile、币种和 join 配置。主机管理员须确认各地域和交换机能通过私网连接同一初始节点，并使用兼容的离线镜像。模板随主机策略绑定账本，已有账本不能直接改写策略。

Manager 仅能选择批准过的名称，不接收新的云密钥或任意资源参数。已撤销购买、尚未暂停、存在受管节点或有未完成操作时禁止切换。选中后会按新模板的每小时上限计算 744 小时预算预占，切换本身不购买实例。
