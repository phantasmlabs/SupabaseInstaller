# 专用 KVM 宿主机的持久隔离

[ha-hold.py](../../scripts/ha-hold.py) 供本地受信生命周期管理器显式调用。执行隔离会停止指定来宾和存储导出、持久屏蔽服务，并将原 PGDATA 子卷切为只读。默认安装不会运行此操作。见证、节点 Agent 和管理 API 均无权触发它。脚本不提供解除隔离、拉起旧主或删除数据的操作。

## 接入前提

仅用于[只读设备适配器](ha-device.md)所述的独占环境。受信管理器必须统一串行化启动、迁移、恢复、导出和挂载，覆盖宿主机重启及异常退出，持有独占控制权直到运维完成隔离后的恢复核对。有独立调度器、额外附件、其他启动路径或共享卷时请勿使用。脚本无法发现外部主机的访问权限。

- Linux x86_64 或 arm64，systemd 系统实例与统一 cgroup v2。每个宿主机只登记一个受保护目标。配置、状态和屏蔽链接所在文件系统须持久化并在服务启动前挂载。锁目录文件系统须支持 Linux immutable 标志。
- 来宾和唯一数据导出服务分别为 `supabase-kvm-<来宾UUID>.service` 与 `supabase-export-<来宾UUID>.service`。服务文件由 root 持有，位于 `/usr/lib/systemd/system`，使用 `Slice=system.slice`、`KillMode=control-group`、`Delegate=no`。必须保证所有来宾和导出进程始终留在各自控制组内，禁止其他导出和套接字激活路径。独占管理器负责停止前授权、撤销其他附件及核实所有存储缓存已持久化。宿主机根文件系统和子卷父目录仅允许 root 写入。
- 按[管理服务手册](ha-management.md)建立专用账号，按设备手册部署 `/etc/supabase-ha-device/config.json`，属主 root、属组 supabase-ha-management、权限 0640 或 0440。原数据子卷 UUID、宿主机 ID、来宾 UUID 以及数据库完整前任租约须由独立管理面核实后登记。

## 一次性安装

在专用宿主机安装程序，首次部署时新建状态目录。已有目录须先核查其内容及持久化状态。丢失原目录时禁止重建空目录继续运行。

```bash
sudo install -o root -g root -m 0755 scripts/ha-hold.py /usr/local/sbin/supabase-ha-hold
sudo install -d -o root -g supabase-ha-management -m 0750 /var/lib/supabase-ha-device
```

在来宾与导出两个服务的 systemd drop-in 中添加启动检查。管理器的其他启动和挂载入口也须执行同一检查，任何非零状态一律拒绝。修改后重新加载 systemd，并由管理器核对两份实际生效的服务定义。配置阶段不得启动、停止或切换正在服务的数据库。

```ini
[Unit]
RequiresMountsFor=/var/lib/supabase-ha-device

[Service]
ExecStartPre=+/usr/local/sbin/supabase-ha-hold allow
```

启动检查须能以宿主机 root 身份读取真实状态目录，且不能被服务依赖、路径隔离或启动参数绕过。持续隔离依赖独占管理器，单次启动检查无法防止不受管理的进程绕过约束。

## 授权与执行

管理器在确认目标就是待隔离旧主、任期未变化且具备停机授权后，传入事先独立批准的配置摘要。摘要绑定 `Target` 和 `Data`，采用 Python `json.dumps(cfg, sort_keys=True, separators=(",", ":"))` 的 UTF-8 字节计算 SHA-256。只读命令 `sudo /usr/local/sbin/supabase-ha-hold digest` 可用于核对，禁止将本机即时输出自动作为批准依据。摘要不能代替对仲裁、任期、业务范围和停机权限的判断。

仅在上述条件全部满足的授权故障处置流程中执行以下命令。

```bash
sudo /usr/local/sbin/supabase-ha-hold acquire "$APPROVED_CONFIG_SHA256"
```

程序在首次操作前锁住状态目录、核实机器及卷并落盘 `intent.json`。随后依次屏蔽并停止来宾和导出服务，核对持久屏蔽、进程退出及控制组为空。同步文件系统后，程序对已固定的 Btrfs 子卷设置只读标志，再次同步并复查身份。最后生成随机获取标识，通过独占创建写入 `hold.json` 并设为不可变。成功输出 `ha-hold-v1-sealed`。管理服务和独立见证仍须各自验证目标、锁连续性、最终 WAL 及租约历史，只有这些条件全部满足才允许签名。

任一步失败时保留现有隔离状态，不自动回滚。存在意图或有效锁时，启动检查持续拒绝。同一登记的未完成意图可由管理器重新核对授权后重试，已封存的相同锁只复核且保留原获取标识。出现残缺记录、锁失效、身份漂移或配置不一致时停止并人工核查。禁止清除记录、取消屏蔽、恢复读写或重启旧主来绕过检查。解除隔离须在旧证明完全停用且旧席已纳入受控恢复流程后，由独占管理器另行执行。

## 验证范围

运行 `python3 -I -B scripts/test-ha-hold.py` 仅使用离线替身，验证操作顺序、失败保持隔离、错误目标拒绝、启动否决、锁不可替换及重复执行。真实 systemd、来宾与导出进程退出、Btrfs 持久性、宿主机重启及外部管理器互斥均须另行验收。
