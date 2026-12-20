# Manager 通过 SSH 添加应用 Worker 的磁盘验证

2026-12-18。范围为 Add Server，不包括新建完整项目、数据库节点和云伸缩组。

## 计量方式

从固定摘要的离线包中保留 K3s、核心镜像、PostgREST v14.12 和 Edge Runtime v1.74.0。预览与传输前读取目标路径可用空间，按设备合并 /opt、/var/lib/supabase-manager-k3s、/var/lib/rancher/k3s 和 /usr/local/bin。每个文件系统分别取传输、暂存、导入三阶段中最大值。导入估算计入镜像内容、解包层、运行时和元数据。数据所在盘另留 512 MiB，其他盘各留 64 MiB。

TestServer 的 amd64 包从 1,545,339,746 字节减为 655,453,026 字节。同盘预检要求 4,604,745,813 字节。实际包、挂载方式和架构不同会改变计算结果。

## 本地受限磁盘演练

在 Docker Desktop ARM64 上使用隔离网络、真实 K3s v1.34.5+k3s1 服务端和 agent。使用有大小上限的 tmpfs 模拟工作盘，复制离线包、启动 agent、等待 Ready、通过 containerd 运行两个镜像的版本命令，再调用安装器清理。只验证启动与导入，不包含操作系统、长期日志、业务写入和生产流量。

| 限额 MiB | 结果 |
| ---: | --- |
| 3520 | PostgREST 可执行，Edge Runtime 解包 libonnxruntime.so 时 ENOSPC |
| 3584 | 成功，峰值 3642632 KiB，清理后 2894956 KiB |
| 3712、3776、3840 | 成功 |

复测前准备 ess_cold_ssh 使用的本地实验镜像和固定版本 ARM64 精简包。只在隔离的本地 Docker 环境执行，实验容器需要 privileged。脚本绕过安装器容量保护以定位极限，生产环境保留动态预检。

```sh
python3 -IB scripts/k3s/worker_disk_smoke.py /path/to/arm64/worker/offline 3520 3584 3712
```

## TestServer 隔离验证

项目入群服务账号生成精简缓存。实际 SSH 传输归档 656,240,640 字节。使用真实挂载点探测，并注入模拟容量，验证恰好达到门槛时告警放行，少 1 字节时拒绝。在独立目录解包，复制安装文件，读取现有 containerd 镜像完整状态，模拟 Ready 标记后运行清理与重复清理。暂存目录从 640,932 KiB 降至 860 KiB，保留离线重启副本，重试校验通过。未执行生产节点重装或外部节点入群。
