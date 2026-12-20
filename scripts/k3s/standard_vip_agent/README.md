# 三节点可漂移入口

本组件仅支持三台节点共用可通告 IPv4 的二层网络。必须向网络管理员预留独立的空闲单播地址，排除 DHCP 池、宿主机、网关、广播、Pod 和 Service 地址段。需要上游允许该地址在三台机器的 MAC 之间移动，并允许 ARP 通告。生产仅开放 TCP 443。已存在的公网地址可由网络层固定映射到此 VIP，或直接使用可路由 VIP。若网络屏蔽 ARP、实施源地址防伪或外网地址只能绑定单独网卡，不配置 `entryVIP`，另行使用上游负载均衡。该组件不会修改云资源、DNS 或防火墙。

## 离线镜像

在可信构建环境的仓库根目录执行。每种目标架构各执行一次，`arch` 可选 `amd64` 或 `arm64`。只使用 Go 标准库和空基础镜像。需使用相应架构或支持该架构的本地 Docker 构建器。

```sh
arch=amd64
work="$(mktemp -d)"
GOOS=linux GOARCH="$arch" CGO_ENABLED=0 go build -trimpath -o "$work/vip" ./scripts/k3s/standard_vip_agent
cp scripts/k3s/standard_vip_agent/Dockerfile "$work/"
docker build --network=none --platform "linux/$arch" -t docker.io/sbi/standard-vip:v1 "$work"
docker save -o "$work/standard-vip-$arch.tar" docker.io/sbi/standard-vip:v1
sha256sum "$work/standard-vip-$arch.tar"
```

将对应架构的归档通过已认证通道复制到 A、B、C，逐台比对可信构建端的 SHA-256 摘要，再在每台主机上执行。

```sh
sudo k3s ctr images import "standard-vip-$(dpkg --print-architecture).tar"
sudo k3s ctr images list | grep -F docker.io/sbi/standard-vip:v1
```

上述架构识别适用于 Debian 和 Ubuntu，其他 Linux 可直接指定归档名。部署强制使用已导入的镜像，不从镜像仓库拉取同名镜像。项目的受信任 HTTPS 绑定中可添加字段 `"entryVIP":"<已预留的 IPv4>"`，然后通过 Manager 部署入口。不要自动挑选空闲 IP。已部署的 VIP 不允许直接覆盖。

## 验证范围

受测试的 K3s 运行时不会为非 root 进程保留 NET_RAW。代理使用只读空基础镜像、容器 UID 0、禁止提权、仅保留 NET_RAW、主机网络 和仅限单个 Lease 的 get、patch 权限。仅在本机 HAProxy 就绪时续租，通过 Kubernetes 的 resourceVersion 处理竞选冲突，租约 12 秒未发生变化后才允许强制接管。超过本地 6 秒的授权窗口即停止答复 ARP。C 恢复后主动请求交接，A 或 B 先停止通告再释放 Lease。代理不会修改网卡地址、仲裁票或 PostgreSQL 状态。

Manager 读取的是 Lease 持有者及续约时间。需要从独立客户端验证域名解析、证书和真实 API 请求，并在演练中验证故障切换。公网路由与 NAT 不能仅通过 Lease 推断。
