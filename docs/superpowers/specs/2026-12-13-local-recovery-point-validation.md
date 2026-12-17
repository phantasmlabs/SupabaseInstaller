# P2 本机恢复点验证记录

2026-12-13 · [操作手册](../../operations/local-recovery-points.md) · [路线图](../plans/2026-12-12-supabase-deployment-modes-ha-dr-roadmap.md) · [数据库备份](2026-12-13-database-backup-validation.md)

## 验证范围

本轮在 macOS 和 Docker Desktop 上验证同一台主机的隔离恢复流程。仅使用随机测试项目、临时目录和专用卷。原安装默认值仍为 `standalone`，集群预览仅支持在 Manager 本机创建恢复点。未启用自动故障切换。

```sh
TMPDIR=/private/tmp make test-local-recovery-points
TMPDIR=/private/tmp make test-database-backups
make test-node-routing
```

`/private/tmp` 用于本次 Docker Desktop 共享目录。Linux 主机可按本机情况设置 `TMPDIR`。准备本地缓存的下列镜像，测试不自动拉取镜像。测试入口见 [Makefile](../../../Makefile) 和 [Docker 测试](../../../apps/provisioner/internal/dbbackup/point_integration_test.go)。

| PostgreSQL 镜像 | 完整本机恢复点测试用时 | 从独立副本取回的内容 |
| --- | --- | --- |
| `supabase/postgres:17.6.1.136` | 13.37 秒 | 15 个文件、1 个 22 字节对象、1 个托管函数及其回滚版本 |
| `public.ecr.aws/supabase/postgres:17.6.1.156` | 14.58 秒 | 同上 |

时间为一次 `TestLocalPointDocker` 的总用时，包含建库、备份、失败样本、编译 CLI 和资源清理。没有测量业务接管时间、可恢复时间窗口或并发容量。

## 成功路径和限制

1. 使用项目的 v0.8.0 初始化 SQL 和独立 `db-config` 卷启动 PostgreSQL 17。通过 `supabase/storage-api:v1.98.7` 的实际 FileBackend 创建对象，覆盖同一版本、删除旧版本和临时对象。最终保留 `recovered-local-object`、`text/plain` 和 `max-age=123`。在临时数据库中手工写入对应的 `storage.objects` 测试行。该步骤未运行完整 Storage HTTP 服务和迁移。
2. 使用项目发布代码写入两个函数版本，采集前后核对文件，对数据库和本机资产分别加密。用真实物理备份在无网络容器内启动 PostgreSQL，从恢复后的对象表核对文件和扩展属性。故意修改数据库行中的版本后再次采集被拒绝，未发布第二个目录。
3. 销毁源数据库容器及配置卷，将原项目移出路径。只复制两份密文、认证清单和另行保管的密钥。离线 CLI 在不加载原 Manager 配置的情况下恢复临时数据库，核验并提取资产到新目录。FileBackend 读回相同内容和属性。使用 `supabase/edge-runtime:v1.79.2` 仅加载硬编码的测试函数，回滚前后在容器回环地址分别获得 HTTP 200 和 `second-release`、`first-release`。单独比对函数环境变量。正式备份和提取代码不执行用户函数。
4. Docker Desktop 在本次 macOS 绑定挂载上对对象扩展属性返回 `ENOTSUP`。因此测试让适配器在 Linux tmpfs 操作，通过 JSON 双向传递实际字节和扩展属性，读取前没有重新上传。尚未验证原生 Ubuntu 直接挂载、生产对象规模或完整网关鉴权。
5. 单独用仓库内 v0.8.0 的 Compose、PG17 覆盖文件、环境及函数模板走 `render.Project` 和 `StageRuntimeFiles`，验证无对象、无用户函数、存在函数环境变量时也能生成恢复点。这个用例以测试引擎替代 PostgreSQL。

## 故障及兼容性

- 文件两次扫描不一致、对象缺失或多余、版本或 ETag 不匹配、内容及扩展属性变化、缺少回滚入口、函数环境键重复或丢失、活动版本漂移、模板改变、软硬链接和未完成轮换均被拒绝。
- 拒绝缺少或损坏的资产、不同恢复点混用、数据库摘要替换、目录表输出截断、既有解包目录、软链接父目录、仓库内目标及冲突的 CLI 参数。已发布恢复点重试只读取原副本。数据库专用 WAL 入口拒绝离散恢复点。
- 旧的空请求及 `{}`、数据库清单格式和历史任务保持兼容。范围不可被后续修改。验证同范围复用、不同范围冲突、远端与外部存储拒绝、重启后恢复任务范围和旧 Provisioner 能力协商。
- 使用缓存的 Storage API v1.60.4、v1.67.20 和 v1.98.7 复现了空前缀生成的上传路径被拒绝，`stub` 前缀均能写入。修正新项目渲染，原有非空目录沿用可信旧布局。16 组旧渲染基线继续匹配，空目录发布前再次检查，未迁移任何存量数据。
- 两个 PostgreSQL 镜像的数据库备份和按目标 WAL 回放回归通过。仓库写满、安装脚本和远端节点路由回归通过。全仓 Go 竞态测试、含集成测试的静态检查和 Linux amd64 双端构建通过。Web 42 个文件共 434 项测试、静态检查及构建通过。Playwright 使用模拟 API 在 1360×940 和 390×844 检查创建、确认、历史和展开清单，未发现横向溢出。临时静态服务缺少 `favicon.ico`，未影响操作。

## 尚未验收

写入排空依赖操作员。两次扫描及数据库对账可发现不一致，不能替代自动写入隔离。仍需在独立故障域验证全量身份密钥、TLS、外部对象版本和删除历史、完整 Server 恢复，以及 Auth、RLS、Realtime、连接池和外部副作用隔离。当前结果不满足 P2 整实例异机验收条件。
