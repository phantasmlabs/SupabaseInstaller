# 双节点项目 Worker 的只读接入

适用于已通过 [Installer 升级](installer-upgrade.md) 验收、具有 schema 68 签名回执、已登记数据库身份及联合恢复点的双数据节点项目。支持标准服务布局和 BGS 使用的项目独立服务布局。已有通用 Worker、无验收回执、见证节点、接管已开启或正在演进的项目均停止办理。常规升级不会自动授予新权限。

接入由主机管理员单独批准。Installer 自动生成项目专属的 systemd 套接字、按需服务、受保护的授权记录及 Manager 启动覆盖。首次接入和恢复原版会短暂停止并重新启动该项目的 Manager，选择管理操作空闲的时间执行。不会重启服务器管理服务、接管控制器、K3s 或 Supabase 工作负载。授权和撤销无需重启，也不修改项目配置、函数源、数据库或对象存储。

## 预检和安装

在 Manager 所在的 Linux 主机以 root 执行。使用 Python 3.10 以上版本。按升级手册独立校验原包和新包，将新包解到单独的、仅 root 可写且允许服务用户遍历的 /opt 子目录。新包的 release.json 应有 `inventoryProtocol=1`。保留原包、原升级目录及其 profile，勿重写原回执或调整控制套接字。

- `KIT` 和 `INSTALLED_KIT` 分别是新包和已验收原包的绝对路径。`MANIFEST` 和 `INSTALLED_MANIFEST` 分别是经独立核对的两个 SHA256SUMS 文件本身的 SHA256。
- `PROFILE` 为原升级使用的受保护 profile。安装、完整复验和恢复原版时，须在原受保护路径提供独立托管的原主密钥和恢复密钥。按原托管流程临时取回并在完成后收回。密钥内容不得出现在命令、环境变量或工单中。
- `OP` 取自该 profile 的 `standard.identity.operation`，为 32 位小写十六进制标识，不含 `ha.k3s-` 前缀。不要使用显示名、节点名或同机其他项目的标识。

在已设置以上变量的 shell 中定义两个调用入口。

```sh
project_worker_access() {
  python3 -IB "$KIT/scripts/k3s/installer_worker.py" \
    --operation "$OP" --manifest "$MANIFEST" "$@"
}
project_worker_release() {
  project_worker_access --installed-kit "$INSTALLED_KIT" \
    --installed-manifest "$INSTALLED_MANIFEST" --profile "$PROFILE" "$@"
}
```

先运行 `project_worker_release install`。核对返回的项目、动作、范围摘要、权限和到期时间。每项变更均需两次调用，第一次仅输出计划，第二次必须使用同一动作本次计划的 `approval`，有效期 10 分钟。计划只用于确认本次操作，授权持续到显式降级或撤销。不得自动把计划输出传给执行命令。

```sh
project_worker_release install --approve "$INSTALL_APPROVAL"
project_worker_release verify
```

Installer 核对原进程、受管服务、主机和集群绑定、联合恢复证据、数据库写入口、两个登记投票节点、一条 TLS 同步流和禁用自动接管的状态。核验 Functions 的 Deployment UID、默认参数、JWT 校验、不可变 ConfigMap、挂载及历史指针。切换前后复验身份，初次启动还须通过真实零权限握手。只有全部成功才允许单独授权。第一次成功应显示 `install`、修订 1 和空权限。

## 独立授权与撤销

在 Manager 的配置页和 Edge Functions 页查看 Project Worker，使用 Refresh 重新取证。后台登录身份须有现有的管理员访问权限。只读配置仍由原服务器管理通道提供。Worker 不可达或证据失配时拒绝返回历史清单，保留原配置通道。

| 命令参数 | 能力 |
| --- | --- |
| `status` | 现场复核当前授权和项目绑定，无需取回托管密钥 |
| `names` | 仅列用户函数名。已授权版本时可降级到此范围 |
| `versions` | 读取名称和当前、上一版本的模块 SHA256 与对应 ConfigMap 创建时间 |
| `revoke` | 收回全部清单权限，保留零权限服务、审计和原配置只读通道 |

例如，只开放名称时先执行 `project_worker_access names`，审核后再执行以下命令。

```sh
project_worker_access names --approve "$NAMES_APPROVAL"
project_worker_access status
```

变更为版本查看须重新运行 `project_worker_access versions` 并单独批准。不会开放源码、发布、回退、删除、日志、变量、凭据或任何配置字段写入。运行状态为 Ready 表示最近一次授权读取确认了部署就绪，不能替代对业务函数的调用验证。

撤销时先运行 `project_worker_access revoke`。核对计划后执行 `project_worker_access revoke --approve "$REVOKE_APPROVAL"`。撤销仅依赖本机已确认的接入范围和授权记录，无需数据库在线或恢复密钥。生效后新的读取不再返回函数信息。已经打开的页面应刷新以移除先前展示的结果。遇到正在读取、并发变更、断裂的记录链或身份冲突，停止并查明原因。不得强改授权文件。

## 恢复原 Manager

若须撤下 Worker 或回退原 Installer，先确认未授权或已撤销，然后运行 `project_worker_release restore` 并审核新的计划。

```sh
project_worker_release restore --approve "$RESTORE_APPROVAL"
```

恢复会核对原始签名回执、启动定义、现有进程、恢复点及项目身份，只移除本次创建且内容一致的 Worker 单元。核验原 schema 68 Manager 后归档授权历史与原回执，重新签认 Manager 实例。此后按原升级手册用原包执行 `installer_upgrade verify`。Worker 接入期间使用 `project_worker_release verify` 做完整复验，常规升级和回退遇到未解除的接入记录将停止。

中断时保留现场。只有已确认本机套接字和两个单元完整、未授权、原回执匹配，并且 Manager 处于可证明的服务边界，才可审核恢复计划。发现启动定义、数据库、节点、修订、函数源或服务实例冲突时，不要覆盖、跳过校验或手工创建放行文件。

## 主机权限边界

套接字为 `/run/sbi-inventory-<OP>.sock`，仅 root 和项目原有 Manager 组可连接，权限为 0660。双方通过内核对端凭据核验系统监听进程和 Manager 服务实例。按 [systemd.service 手册](https://man7.org/linux/man-pages/man5/systemd.service.5.html) 的执行前缀规则，`!` 配合 DynamicUser 分配项目专属身份，由固定校验程序自行降权。校验程序不解析客户端命令。它仅向无附加组的低权限子进程传递已过滤的清单，由子进程处理唯一的 inventory 请求。Manager 和子进程均不取得 kubeconfig。

`/var/lib/sbi-inventory-<OP>` 由 root 独占，保存范围、启用证据、逐次授权记录和当前修订。恢复原版后按范围摘要归档。不要删除目录、复用其他项目的服务或设置通用 `CLUSTER_PROJECT_SOCKET_DIR`。
