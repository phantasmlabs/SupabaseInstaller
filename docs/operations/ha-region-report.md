# 在 Manager 登记恢复集群

> 历史记录。原生 HA 实验、离线迁移和区域恢复工具已退出主线，以下旧命令不适用于当前发行包。当前操作见 [V3 手册](k3s-v3.md)。

集群模式的管理员可在 **Clusters → Recovered clusters** 登记已接管的恢复集群、查看当前主从和最后上报时间、退役登记。迁移 056 保存登记、公钥、任期、最新状态及已退役的尝试。恢复地域保留独立控制器和见证。登记不分配 Agent 操作权限，不接管路由，也不会启动、停止或删除项目。

## 生成公开登记材料

完成[入口角色安装](ha-delivery.md#地域角色安装)和首次激活。入口机需安装 OpenSSL 3，系统时间与 Manager 同步。以下示例部署在入口机，以 root 执行，将 app 替换成计时器实例名。每个恢复批次使用独立签名密钥。已存在密钥时保留原件，禁止复用数据库、TLS 或 Manager 主密钥。

```sh
set -eu
umask 077
install -d -m 0700 /etc/supabase-ha-report
cd /etc/supabase-ha-report
(set -C; openssl genpkey -algorithm ED25519 > app.pem)
```

保存为 `/etc/supabase-ha-report/app.json`。此文件、签名私钥及站点配置均须为 root 所有的独立 0600 普通文件。site 为入口计时器使用的同一份站点配置。manager 填 HTTPS 源地址，使用系统信任库时省略 ca。

```json
{
  "site": "/etc/supabase-ha-site/app.json",
  "key": "/etc/supabase-ha-report/app.pem",
  "manager": "https://manager.example.org",
  "ca": "/etc/supabase-ha-report/manager-ca.pem"
}
```

```sh
python3 -I -B /usr/local/lib/supabase-ha/ha-region-report.py enrollment \
  --config /etc/supabase-ha-report/app.json
```

仅复制该命令输出的公开 JSON 到 **Register a recovery**。通过独立渠道核对项目、系统标识、清单、控制器、见证、任期和公钥，再输入项目 ID 提交。不能把 app.pem 或应用密钥粘贴到页面。

## 开启状态上报

为入口机 `supabase-ha-region@app.service` 创建以下 systemd drop-in，例如 `/etc/systemd/system/supabase-ha-region@app.service.d/report.conf`。执行 `systemctl daemon-reload`，确认 `supabase-ha-region@app.timer` 已启用。下次入口检查完成时向 Manager 发送签名状态，查询日志用 `journalctl -u supabase-ha-region@app.service`。Manager 不可达时上报失败，控制器按自身证明继续保护写权限。

```ini
[Service]
Environment=HA_REPORT_CONFIG=/etc/supabase-ha-report/app.json
```

| 状态 | 含义 |
| --- | --- |
| pending | 已登记，尚未收到有效报告 |
| healthy | A 写主、B/C 两从和当前入口检查通过 |
| degraded | B 或 C 已接管，只有一个从库，需安排恢复冗余 |
| fenced | 本次检查已确认入口关闭、本地写服务已屏蔽。单独核对外部写权限 |
| stale | 超过 120 秒未收到新报告，不能据此判断当前写主 |
| retired | 停止接受本批次报告，底层服务保持原状 |

报告使用 Ed25519 对域前缀 `SBI-HA-RECOVERY-V1`、一个换行符与原始 JSON 字节签名。Manager 按登记身份、时间和递增序号核验。拒绝切回 A 或同一任期再次提升。选主期间可能先看到 fenced，再看到 degraded。退役要核对当前修订，若并发收到新报告需刷新后重试。新地域任期须使用新恢复尝试重新登记。退役前如仅需停报，移除对应的 report.conf 并重新加载 systemd，保留保护计时器。
