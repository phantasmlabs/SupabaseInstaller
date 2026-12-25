# 官方模板与离线构建

单机 Manager 通过 Provisioner 获取官方稳定版，不需要手工准备下列文件。以下步骤适用于 K3s 构建机、HA 校验和需要真实运行时的集成测试。准备机需要项目指定的 Go 工具链。离线节点只读取已打包的文件。

## 选择发布快照

在可信的仓库根目录运行。命令从官方仓库选择最高的稳定版本号，在标准错误输出发行标签与 SHA-256，在标准输出返回缓存目录。首次下载需要网络。复现已有版本时，补充 `-ref self-hosted/vX.Y.Z` 并指定已有缓存。

```bash
SBI_TEMPLATE_SNAPSHOT=$(go run ./apps/provisioner/cmd/official-template -cache "$HOME/.cache/sbi/templates")
export SBI_TEMPLATE_SNAPSHOT
export SBI_TEMPLATE_SHA256='<经核对的 64 位文件集 SHA-256>'
sh scripts/verify-template.sh
```

也可以直接设置两个环境变量指向已有的绝对路径和受信摘要。目录中应包含 `manifest.json` 和 `files/`。校验脚本接受相同顺序的两个位置参数。校验会重算完整文件集摘要，拒绝篡改和符号链接。摘要用于固定内容，发布来源的可信度仍需单独确认。不要使用 tests/testdata 下的模拟样本部署。

## K3s 与 HA 数据库镜像

```bash
python3 -B scripts/k3s/supabase_sql.py
python3 -IB scripts/k3s/standard_airgap/installer.py standard-installer.tar.gz
```

脚本从验证后的快照提取八个初始化 SQL 文件到 `scripts/k3s/supabase-init/`，同时生成含版本、原始摘要和各文件摘要的清单。此目录由构建生成，Git 忽略。重复执行只接受同一份完好输入。切换发行版请使用干净的构建目录，保存原始缓存供回退。缺少所需脚本的旧快照无法构建新包。

完整重建脚本 `scripts/k3s/standard_airgap/rebuild.sh` 会先执行提取。标准安装包、阿里云发布包、SSH 部署包携带同一份 SQL 和清单。仅复制脚本部署时也需要完整携带生成目录。离线目标安装前校验外层发行包，再按清单验证 SQL。已有数据库继续使用原有 Secret 和数据目录，新增脚本只在新建数据库时执行。

## HA 和集成测试

在保留两个环境变量的终端执行 HA 检查、HA 实验、备份 Docker 测试或 `SUPABASE_MANAGER_E2E_LOCAL_TEMPLATE=1` 验收。它们直接读取校验过的快照。HA 实验脚本需要可用的 Go 工具链及本地模块缓存。离线渲染、模拟 Agent 和普通 Go 单测使用独立测试样本，无需准备快照。

```bash
sample=apps/provisioner/cmd/ha-app-check/testdata
go run ./apps/provisioner/cmd/ha-app-check "$sample/allocation.json" "$sample/server.json"
```

## 新旧数据库的恢复点

self-hosted/v0.8.7 的初始化 SQL 只设置 JWT 有效期。Installer 在应用配置时登记数据库身份，不向 PostgreSQL 补写 JWT 明文。旧库的原有身份设置继续接受核验。Manager 在启动时检查本机或远程独立部署并自动迁移。HA 和 K3s 使用[各自的登记入口](../audits/database-identity-upgrade.md)。核验通过后，请创建并演练新的本机恢复点，无需重新应用配置。详见[核对 JWT 身份](local-recovery-points.md#核对-jwt-身份)。
