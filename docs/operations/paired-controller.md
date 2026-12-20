# Elastic HA 双端控制器

适用于原安装账本仍在 A 上、内嵌 etcd 和同步复制已启用的 V3 Mixed 项目。A、B 各运行一个受信任的宿主机进程。它们使用本机 K3s 身份，Manager 无需持有集群管理员密钥。C 参与 etcd 投票和仲裁心跳校验，不保存 PostgreSQL WAL。

## 新增节点时自动启用

1. Manager 通过既有 SSH 会话向新 Mixed B 交付配套版本和 `sbi-starter-peer@<项目>.service`，只传递集群、项目、操作和对象 UID 绑定。A 的安装密钥和 kubeconfig 不会复制到 B。
2. A 在项目命名空间创建待命 Secret。B 定期检查这个固定 UID 的对象，两节点阶段只等待。切勿让普通工作负载读取、替换或修改此 Secret。
3. 独立 Witness 加入后，A 在原账本锁内记录绑定，原 `sbi-starter-ha@<项目>.service` 改走双端控制流程。控制器校验三节点及见证新鲜度，激活共享账本。没有绑定的原项目继续使用原流程。
4. 任期、持有人、操作中标记及故障恢复状态同存于一个对象。接管方连续观察到至少 15 秒版本不变，且见证心跳有效，才能按资源版本比较并交换。每次写入携带上次确认的版本。A 恢复后同步最新账本，旧持有人不能覆盖新任期。
5. `watch` 阶段只采样与更新账本。数据库晋升、隔离、重建和路由变更期间禁止超时抢占。若此时控制器崩溃，需要先独立确认原执行进程已终止，并核查数据库、路由和账本后再恢复。禁止直接删除 Secret、清空忙标记或重置本地账本。无法确认隔离时保持备库只读，缺少第二份持久副本时不放开写入。

## 已有三节点升级

先确保两个宿主机都安装同一版本的脚本，原项目有同步采样且没有迁移、发布或故障恢复任务。停止 A 的旧控制器，在 A 执行一次以下命令。请将变量替换为受信任安装配置中的项目名和 kube-system UID。将输出重定向到仅 root 可读的绑定文件。

```sh
umask 077
systemctl stop "sbi-starter-ha@$PROJECT.service"
python3 -IB /opt/sbi/scripts/k3s/v3.py watch --initialize-pair \
  --state "/var/lib/sbi/v3/$PROJECT" --authorize-cluster "$CLUSTER_UID" \
  --kubeconfig /etc/rancher/k3s/k3s.yaml > "$PROJECT-controller.json"
```

仅在初始化成功后，用可信文件通道把该 JSON 放到 B 的 `/etc/sbi/manager/<项目>-controller.json`，权限 0600。将 `scripts/k3s/sbi-starter-peer@.service` 安装到 B 的 `/etc/systemd/system/`，重载 systemd 并启用 `sbi-starter-peer@<项目>.service`。重新启动 A 的新版 `sbi-starter-ha@<项目>.service`。两端日志应分别出现 watch 与 following。若初始化中断，原控制器会拒绝退回本地模式，先核验 Secret UID、项目归属和账本后恢复绑定。不要降级到不识别双端绑定的版本。涉及离线迁移、账本还原及修改成员的维护操作前，须暂停两端并核对两个账本。

## 本地演练边界

`standard_entry_smoke.py` 在 B 已晋升后，使用 B 本地 API 和 A 本地 API 运行两个控制器实例。暂停整个 B 容器并停止其控制循环，确认 A 取得新任期。等待 B 的节点状态变为不可用后验证 A 仍只读且 102 条记录完整。恢复 B 后验证旧任写入冲突、同步复制恢复及订单数。演练使用宿主机 Python 调用真实控制逻辑，替换了 SSH 和 systemd 的传输与启动，未模拟独立云主机断电或带外电源隔离。
