# Manager 跨主机接管与双管理入口

本方案供集群模式预部署。Manager 保持一个写进程。两台 Linux 控制主机依靠 Pacemaker、独立仲裁和外部强制隔离设备接管同一块高可用存储。两个独立入口只转发 TLS。当前验证覆盖单引擎容器故障及模拟资源代理，物理拔电和存储切换仍待验收。

## 先确认故障边界

- 选用具备独占读写挂载能力的冗余块存储。只允许当前主机挂载 ext4 或 XFS 到 /srv/sbi-manager，禁止开机自动挂载、双挂载、NFS 和复制运行中的 SQLite 文件。卷内保留整个控制目录，包括数据库、WAL 和上传暂存。跨主机不能靠文件锁或超时抢占。
- 两个控制节点配置独立见证，强制启用 STONITH，丧失多数派时停止资源。先在空载环境验证双向断电隔离及存储写权限撤销。无法确认旧主停止或隔离成功时禁止备机挂卷。资源代理只读取集群声明和本机挂载，无法自行验证隔离设备有效性。
- 在两台主机预置相同版本的镜像、控制密钥、授权库命名空间、项目凭据及 HA 网络访问条件。Provisioner 和项目目录是主机本地资源。逐项验证备机能访问目标项目与依赖，避免把本机 Docker 项目当成随卷迁移的资源。三个授权 etcd 成员与 Patroni 仲裁分开部署。
- 先按[备份与回滚](manager-failover.md)做加密备份和隔离试还原。禁用原有 Compose、自启任务和旧版本服务，保留原卷离线。不要叠加同机 manager-ha 配置。

## 控制主机预置

将仓库部署文件放在 /opt/sbi/deploy。将 [OCF 代理](../../deploy/ocf/manager) 安装到两机本地 OCF 目录的 resource.d/sbi/manager，属主 root，权限 0755。需要 Linux Python 3、findmnt、crm_mon XML 输出和支持 !override 的 Docker Compose。配置 /etc/sbi-manager/site.env 为 root 独占，沿用[登录配置](social-login.md)与[专用授权库配置](manager-failover.md)，额外核对下表。

| 参数 | 约束 |
| --- | --- |
| MANAGER_MODE、MANAGER_IMAGE_TAG | cluster，固定到已验收镜像版本 |
| MANAGER_SITE_IP | 每台主机各自的 RFC1918 地址。8443 只允许两个管理入口访问 |
| PUBLIC_ORIGIN | 两端一致的管理 HTTPS 源，无路径和尾斜杠 |
| MANAGER_VOLUME_ID | 首次用 openssl rand -hex 16 生成一次，两端保持一致。与文件系统 UUID 分开管理 |
| MASTER_ENCRYPTION_KEY、PROVISIONER_TOKEN | 沿用原密钥和对应本机 Provisioner 的令牌 |
| SOCIAL_ETCD_ENDPOINTS、SOCIAL_GRANT_EPOCH、SOCIAL_ETCD_TLS_DIR | 同一专用三节点授权库、同一命名空间、本机 mTLS 客户端目录 |

在 /etc/sbi-manager/tls 放置匹配管理域名的 server.crt、server.key 和 ca-bundle.crt。信任包包含常规受信根和内部 CA。镜像 UID 10001 需要读取证书、私钥并读写控制目录。限制其他账号访问。在两机使用相同的 Compose 项目名和以下文件顺序。

```sh
cd /opt/sbi/deploy
control_compose() {
  docker compose -p sbi-control --env-file /etc/sbi-manager/site.env \
    -f docker-compose.yml -f docker-compose.social.yml \
    -f docker-compose.social-ha.yml -f docker-compose.grant-quorum.yml \
    -f docker-compose.manager-site.yml "$@"
}
control_compose config --quiet
control_compose up -d --no-deps --no-build --pull never provisioner
```

确认原主停机、卷仅挂到初始化节点、原管理员已存在、原密钥可以解密已有凭据后，仅首次离线执行 `control_compose run --rm --no-deps manager seal-volume`。绑定只记录当前密钥和卷 ID 的 HMAC，无法判断首次提供的密钥是否正确，也无法区分原卷和完整克隆。重复绑定会失败。切换时禁止重新绑定或初始化空库。

在 Pacemaker 中按顺序把独占块设备激活、Filesystem 和 ocf:sbi:manager 放进同一个非克隆资源组。设置 fs_uuid 为设备实际文件系统 UUID。建议 start 240 秒、stop 150 秒、monitor 间隔 10 秒且超时 30 秒，停止失败触发 fencing。检查 crm_mon 输出包含有仲裁的 current_dc、stonith-enabled=true 和 no-quorum-policy=stop。缺字段时代理拒绝接管。由集群启动 Manager 和两个网关，停止时逆序释放。禁止直接运行整套 compose up 或手动调用代理 start。监控故障时先检查依赖，避免两个站点因共同故障反复切换。

## 双管理入口

两台不同故障域的入口主机各自预载同版本 Manager 镜像和 ca-bundle.crt。只提供 MANAGER_IMAGE_TAG、PUBLIC_ORIGIN、各自的 MANAGER_ENTRY_IP 与相同的 MANAGER_BACKENDS（例如 10.1.1.10,10.1.1.11）。执行 `docker compose -f /opt/sbi/deploy/docker-compose.manager-entry.yml up -d`。入口无需控制密钥或服务端私钥。

在冗余上游负载均衡器或支持健康摘除的 DNS 配置两个 443 地址。用管理域名作为 SNI 和 Host 校验证书，GET /health/ready 必须返回 204。分别用 curl --resolve 指向各入口验证，再通过统一域名复查。单个固定入口地址仍会造成单点。入口仅在 TCP 建连失败时尝试下一个地址，连接中断后先核查写操作结果。管理探针检查控制库和 Provisioner，另外监控授权库和登录回调。登录流量需在两机各自配置本地反代到 127.0.0.1 的 18081、18082，按健康状态导流到活动站点。

## 验收与回退

按[离线演练](ha-lab.md)准备 arm64 缓存后在仓库根目录执行。

```sh
python3 -I -B scripts/test-manager-site.py
python3 -I -B scripts/ha-lab/social.py --joint "$work"
```

2026-12-15 两轮同时停止 PostgreSQL 主节点、Manager A、管理入口 A 和专用授权库主节点。故障前签发模拟微信登录状态，确认旧进程退出后才启动 B。入口 B 使用原管理员登录，新授权主节点恢复就绪，在 PostgreSQL 选举中提交原回调。两次均由 pg-b 接管，原用户、回调防重放、旧会话刷新和双用户 RLS 复查通过。

| 轮次 | 管理员登录 | 授权库就绪 | 全流程复查 |
| --- | ---: | ---: | ---: |
| 首轮 | 2.50 秒 | 3.41 秒 | 57.36 秒 |
| 增加 TLS 就绪探针后 | 5.88 秒 | 6.68 秒 | 49.88 秒 |

各项为观测耗时，包含轮询和串行检查。全流程从故障准备开始计时。两轮共用单个 Docker 引擎，临时卷模拟存储，脚本检查容器退出，登录进程通过共享套接字继续运行。第二轮 Provisioner 只模拟健康响应。未验收跨机卷卸载、真实 STONITH、网关随迁、上游摘除或真实渠道。

双机验收须在隔离预发布环境逐项执行并记录时间。

1. 计划迁移，核对旧主三个容器停止、卸卷、备机独占挂载、原管理员和两个网关恢复。分别关闭任一入口，通过统一域名验证健康摘除。
2. 模拟网络分区和隔离设备失效，确认无仲裁一侧停止，隔离结果不明时备机保持停止。验证无并发写入。恢复仲裁后先查设备归属。
3. 重复四项联合故障，记录断电确认、卷接管、域名恢复、回调结果、身份数量和 RLS。测试旧主重启不能自启写进程，再执行计划回切。
4. 若失败，先停止入口导流和资源组，确认全部写入者停止且卷已卸载。只在一个节点恢复已验证的兼容镜像与配套卷。回退到绑定前备份会丢失备份后的变化，须先核对差异。按回滚手册轮换授权命名空间，拒绝旧授权状态。
