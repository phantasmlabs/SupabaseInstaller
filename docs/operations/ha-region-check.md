# 区域恢复交付前的本机检查

> 历史记录。原生 HA 实验、离线迁移和区域恢复工具已退出主线，以下旧命令不适用于当前发行包。当前操作见 [V3 手册](k3s-v3.md)。

在各角色安装完成、配置和密钥已就位后，以对应服务账户执行本机命令。配置文件使用绝对路径，权限设为 `0600`。入口机须已完成隔离恢复，已写入关闭入口的 Nginx 片段，且尚未开始切换。请保留已有切换的授权记录，已有记录时应按原流程恢复操作。

```sh
# 入口机
/usr/bin/python3 -I -B /usr/local/lib/supabase-ha/check-ha-region.py site --config /etc/supabase-region/site.json

# 独立授权机。PLAN 为本次切换计划的 64 位小写十六进制摘要
/usr/bin/python3 -I -B /usr/local/lib/supabase-ha/check-ha-region.py guard --config "/etc/supabase-ha-guard/${PLAN}.json"

# 独立见证机
/usr/bin/python3 -I -B /usr/local/lib/supabase-ha/check-ha-region.py witness --config /etc/supabase-region/witness.json
```

- 入口机核对计划、隔离恢复记录、区域清单、签名及 pgsodium 密钥摘要、控制器和重建脚本与配置、目标服务、见证 SSH 文件、授权目录和磁盘上的关闭片段。检查本机 Docker、systemd、Nginx 和 SSH 命令路径。
- [授权机](ha-guard.md)核对私有目录、计划文件名、应用脚本、应用配置、发布内容、区域清单、S3 目标、密钥摘要、实例标识和租约 TLS 文件。检查 Docker、标准位置的 Compose 插件和 Python AWS SDK。自定义插件目录需另行核对，检查器只识别用户和系统默认目录。
- [见证机](ha-region-control.md)核对登记字段、集群标识、TLS 文件及客户端证书与私钥匹配关系，检查证明程序的可执行权限和摘要，或证明通道的 SSH 配置文件。

成功返回码为 0，输出的 `status` 为 `offline-ready`。失败返回码为 1，`stage` 为 `config`、`bindings` 或 `dependencies`，依次检查配置读取与权限、角色文件与绑定、运行依赖。检查器只读本地文件，不打印配置值、文件内容或底层错误，不执行证明程序，不连接服务。

三台机器各自通过后，仍需独立比对跨机登记、计划及重建摘要。此检查不核实远端权限、实际运行状态、证书信任链、数据目录全量摘要或接管结果。
