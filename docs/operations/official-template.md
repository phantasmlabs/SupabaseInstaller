# 官方模板与离线构建

单机 Manager 通过 Provisioner 获取已审阅的官方稳定版。以下步骤用于在本机验证模板、安装和回退，需要 Go 工具链和 Docker Compose。

## 选择发布快照

在可信的仓库根目录运行。命令从官方仓库读取指定稳定版本，在标准错误输出发行标签与 SHA-256，在标准输出返回缓存目录。首次下载需要网络。选择其他候选版本时，替换 `-ref self-hosted/vX.Y.Z` 并指定已有缓存。

```bash
SBI_TEMPLATE_SNAPSHOT=$(go run ./apps/provisioner/cmd/official-template -ref self-hosted/v0.8.7 -cache "$HOME/.cache/sbi/templates")
export SBI_TEMPLATE_SNAPSHOT
export SBI_TEMPLATE_SHA256='<经核对的 64 位文件集 SHA-256>'
sh scripts/verify-template.sh
```

也可以直接设置两个环境变量指向已有的绝对路径和受信摘要。目录中应包含 `manifest.json` 和 `files/`。校验脚本接受相同顺序的两个位置参数。校验会重算完整文件集摘要，拒绝篡改和符号链接。摘要用于固定内容，发布来源的可信度仍需单独确认。不要使用 tests/testdata 下的模拟样本部署。

## 单机集成测试

在同一个终端运行，保留已验证的快照和摘要。

```bash
export SBI_TEST_TEMPLATE_CACHE="$(dirname "$SBI_TEMPLATE_SNAPSHOT")"
SUPABASE_MANAGER_E2E_LOCAL_TEMPLATE=1 bash scripts/run-acceptance.sh --functions
```

## Compose 同版本修复和回退演练

在 **Actions → Update Supabase runtime** 发起新的同步操作，即使标签相同也会检查挂载文件。Worker 的预期内容由官方源文件和后台配置生成。遇到 `runtime file conflict` 时操作会停止，请保留报错路径的本地副本并核对来源。不要用手工改写项目缓存的方式消除冲突。详见[更新与恢复](../audits/official-runtime-upgrade.md#已有单机项目的更新与恢复)。

使用同一缓存准备前一版官方模板。本机需有 `supabase/edge-runtime:v1.79.2`、目标模板指定的 Edge Runtime、`postgres:16` 和 `busybox:1.37.0`。测试使用独立的数据库卷，检查模板升级、回退、同版本修复和本地修改冲突。

```bash
go run ./apps/provisioner/cmd/official-template -cache "$SBI_TEST_TEMPLATE_CACHE" -ref self-hosted/v0.8.6
SBI_DOCKER_TEMPLATE_TEST=1 SBI_RELEASE_CACHE="$SBI_TEST_TEMPLATE_CACHE" \
  go test -tags integration -count=1 -v -run '^TestDockerTemplateRepair$' ./apps/provisioner/internal/projectfs
```

## 新旧数据库的恢复点

self-hosted/v0.8.7 的初始化 SQL 只设置 JWT 有效期。Installer 在应用配置时登记数据库身份，不向 PostgreSQL 补写 JWT 明文。旧库的原有身份设置继续接受核验。Manager 在启动时检查本机或远程独立部署并自动迁移。核验通过后，请创建并演练新的本机恢复点，无需重新应用配置。详见[核对 JWT 身份](local-recovery-points.md#核对-jwt-身份)。

## 发行清单与兼容边界

部署依据是 `apps/provisioner/internal/officialtemplate/releases.json`。命令行的 latest 只用于发现候选。构建机可用 `go run ./apps/provisioner/cmd/official-template -manifest` 从已选缓存导出标签、提交、文件和 SQL 摘要。审阅时还需对照官方 upgrades.json，核实各镜像索引、linux/amd64 和 linux/arm64 的平台清单与配置摘要，在清单中登记兼容路径。旧缓存缺少提交号时，仅在文件集与已审阅记录完全一致时复用。不得通过修改缓存元数据处理冲突。

- Compose 新装选择 v0.8.7，显式升级支持 v0.8.6 到 v0.8.7。已有其他版本保留日常配置能力。未知基线只报告受管文件差异，禁止自动覆盖。官方清单中提示的 Storage RLS 和 Edge Runtime 移除功能会触发检查。静态检查无法证明动态导入或远端依赖兼容，发布前仍须核验业务函数。回退使用原有代际补偿，不能据此推断任意数据库迁移可逆。

## 需要独立迁移的变更

PostgreSQL 大版本、扩展不兼容或不可逆 schema 变更须另立迁移计划。先在新卷恢复联合备份并验证账号、租户对象和函数，再同步增量。记录停写时刻及最终 LSN，验证追平、业务校验和、同步副本与唯一写入口后才能切流。切流前可放弃新卷并恢复原入口。切流后如有新增写入，必须停写并验证反向同步或者前向修复。无法证明完整性时保持隔离，保留两侧卷和日志。
