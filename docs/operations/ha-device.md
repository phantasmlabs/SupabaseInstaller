# 受控 KVM 实验环境的只读设备适配器

[管理服务](ha-management.md)在独立于来宾系统的宿主机上调用 [ha-device.py](../../scripts/ha-device.py)。该实现适用于专用 Linux x86_64 或 arm64 宿主机、由 systemd 独占管理的 QEMU/KVM 来宾，以及由宿主机导出给来宾的独立 Btrfs 数据子卷。普通云主机、共享 SAN、多宿主调度或仅具备停机查询的环境需另配设备适配器。

符合下列独占管理条件时，受信生命周期管理器可接入[持久隔离程序](ha-hold.md)。见证和管理 API 仍然只有读取权限。

## 必须先具备的隔离能力

受信宿主机管理器必须独占所有启动、迁移、恢复、自动拉起和卷挂载路径。由它完成旧来宾关机、确认所有进程退出、禁止重启、撤销数据卷全部导出与附件、持久化写入并将原始 Btrfs 子卷设为只读。隔离期间不得允许任何其他客户挂载数据卷。管理器必须在开机恢复后继续强制执行锁。适配器只核验已生效的锁，不授予管理服务操作设备的权限。

- 主机 ID 格式为宿主机的 32 位小写十六进制 `/etc/machine-id`、斜杠和来宾 UUID。管理器须将来宾 UUID 绑定到唯一的 `supabase-kvm-<来宾UUID>.service`。适配器要求 `/etc/systemd/system` 中有 root 持有、指向 `/dev/null` 的持久屏蔽链接，同时 systemd 已加载屏蔽、服务完全停止且没有主进程。
- 卷 ID 为原始 PGDATA 子卷的小写规范 UUID。适配器直接查询 [Linux Btrfs 内核接口](https://github.com/torvalds/linux/blob/v6.8/include/uapi/linux/btrfs.h#L792-L842)核对 UUID、只读标志及代次。快照副本、只读 bind mount 或普通文件系统上的目录不足以证明隔离。
- 外部管理器必须在所有隔离条件生效后发布 `/var/lib/supabase-ha-device/hold.json`，整个持锁期间强制禁止重新启动和任何卷附加。文件须由 root 持有，只有一个硬链接，权限 0440 或 0640，设置 Linux immutable 标志。仅允许两个字段，`Target` 与配置完整一致，`Acquisition` 为每次成功隔离后由管理器新生成的 32 字节随机数的小写十六进制编码。释放前先撤销锁对象，重新隔离必须生成新标识。适配器将标识、锁文件及屏蔽链接元数据、子卷代次和宿主机启动 ID 一并绑定。手工编造锁文件、读取监控记录、仅检查停止状态都不能提供连续性。若现场管理器无法保证这些约束，禁止使用该适配器。

## 安装

先安装发行版 Python 3 和 PostgreSQL 17 工具，确认 `/usr/bin/python3`、`/usr/bin/systemctl`、`/usr/lib/postgresql/17/bin/pg_controldata` 与 `pg_waldump` 均可用。准备由 root 保管的配置源文件 `/root/ha-device.json`。文件只接受两个字段，`Target` 对象完整复制管理服务 `management.json` 的 `target`，`Data` 是原始 PGDATA 子卷根目录的绝对路径，不允许符号链接。

```bash
sudo ./scripts/install-ha-management.sh prepare
sudo install -o root -g root -m 0755 scripts/ha-device.py /opt/supabase-ha-management/device
sudo install -d -o root -g supabase-ha-management -m 0750 /etc/supabase-ha-device
sudo install -o root -g supabase-ha-management -m 0640 /root/ha-device.json /etc/supabase-ha-device/config.json
sha256sum /opt/supabase-ha-management/device
```

配置和锁文件的父目录必须由 root 持有，不允许同组或其他用户写入。通过最小范围只读 ACL 提供服务账号对锁对象、PG_VERSION、global/pg_control、pg_wal 及所需目录的读取和遍历权限。禁止赋予修改、启动来宾或操作挂载的权限。确认服务账号可通过本机 D-Bus 读取 systemd 单元状态。随后按[管理服务安装步骤](ha-management.md)登记 mTLS 身份。服务启动时计算适配器摘要，运行期间检测到变更即拒绝查询。任期变化时同步替换配置中的 Target。

## 离线 WAL 核验

适配器核对 PG17 控制文件中的系统标识、时间线和 16 MiB 段大小。使用 pg_waldump 从精确检查点向后扫描，要求统计结果的终点与首个零长度记录位置相符，并对该位置之后的段内容逐字节检查。检查点位置本身不作为最终 WAL。检测到非零尾部、回收段残留、段边界、损坏、读取超时、身份不符或隔离锁变化时拒绝提供位置。这可能使部分正常停机或写入繁忙的环境保持停写。仅在现场核验通过后启用。

本地运行 `python3 -I scripts/test-ha-device.py` 检查隔离和拒绝路径，运行 `bash scripts/test-ha-device-postgres.sh` 在隔离容器中对照 PG17 事务写入后的实际 flush LSN，验证异常尾部被拒绝。真实宿主机、持久锁管理器、Btrfs 及挂载策略仍须在目标环境验证。
