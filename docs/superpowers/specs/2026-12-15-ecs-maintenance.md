# ECS 四机维护和故障演练

2026 年 12 月 15 日，北京时间。实验分配为 ecs-lab。管理机独立运行 Manager 和 Provisioner，三台数据机运行三席。故障域按主机划分，未验证跨可用区容灾。

## 数据盘迁移

通过 Manager 进入维护，按原 etcd 运行 ID 整组停服。确认每台仅余 Agent 和该实验的两个命名卷后，按 C、B、A 顺序逐机停止 Docker。用 rsync 保留权限、硬链接、ACL 和扩展属性，校验内容和属性，排除 Docker 按底层设备创建的 backingFsBlockDev。三台的校验差异均为空。

每台 100 GiB ext4 数据盘按 UUID 挂载到 /opt/supabase-manager/projects。其下 .ecs-docker-volumes 绑定挂载到 /var/lib/docker/volumes。Docker 服务通过 RequiresMountsFor 和启动前挂载检查依赖此挂载。此设置会影响这些实验主机今后新增的本地 Docker 卷。三台 Docker 已分别重启，六个卷目录与各自数据盘的设备号一致。未做操作系统重启测试。

原卷目录仍在系统盘，由绑定挂载覆盖。原副本冻结于维护时刻，不能在运行中卸载挂载或直接切回旧副本。保留当前数据和维护后新增 WAL，回退前需要停服并确认一致性。这些副本不能替代独立备份。

解除维护并续建原分配后，PostgreSQL 系统标识保持一致，Manager 返回 private-ready。

## 已验证

| 场景 | 观察 |
| --- | --- |
| 计划切主 | 23:08:49 至 23:09:24，A 切至 B，复核角色和写路由均为 B |
| 计划回切 | 23:09:53 至 23:10:24，B 回到 A，写路由恢复为 A |
| C 数据库容器断网 50 秒 | 23:11:06 至 23:11:56，前 19 秒内的复核仍返回 running，短时状态可能滞后 |
| C 数据库容器断网 115 秒 | 23:12:15 至 23:14:10。23:13:34 复核返回 409 HA_STANDBY_CHANGED。隔离期间两轮三席 REST 和 Functions 健康请求全部返回 200，写入口为 A |
| C 恢复 | 23:14:14 观察到新复制连接，23:14:25 前 Manager 复核返回 running |
| Manager 停止 | 23:14:35 确认退出，23:14:39 和 23:14:53 两轮共 12 次 HTTP 检查均为 200。23:15:14 就绪，三席网关复核通过，写路由为 A |

时间包括命令和复核开销。健康请求仅覆盖 /rest/v1/ 与 /functions/v1/health。未验证故障期间业务写入连续性、零数据丢失或生产 RTO。

## 待验证

原主整机失联后的自动接管仍需可靠的旧主隔离和独立见证，详见[实机清单](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-aliyun-lab.md)。本轮没有断电、强制升主、压测或异地恢复。实验集群内部证书于北京时间 2026 年 12 月 16 日 22:27:05 到期，保留环境时需提前轮换。
