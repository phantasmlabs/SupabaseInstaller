# Supabase 官方模板与升级链路审计

## 结论

单机生产路径已经动态获取官方 Docker 模板。旧项目升级时，Provisioner 渲染了新 Compose、环境变量和元数据，却只在项目目录不存在或可以安全初始化时复制官方文件。已有项目因此可能同时使用新镜像、旧网关文件、旧 main Worker 和旧项目快照。只看 project.json 的版本号无法判断同步是否完成。

## 实际调用与依赖

| 环节 | 代码位置 | 行为 |
| --- | --- | --- |
| 单机安装 | apps/manager/internal/project/configuration.go、apps/manager/internal/install/orchestrator.go、apps/provisioner/internal/runtime/backend.go | 新项目使用 self-hosted/latest。生产 Backend 创建 officialtemplate.Source。 |
| 版本解析 | apps/provisioner/internal/officialtemplate/source.go | 筛选 self-hosted/vX.Y.Z 数字标签，按版本排序，解析到 commit 并下载 docker/。全局 .manager-template-cache 按标签保存带摘要的快照。 |
| 后台升级 | apps/manager/internal/httpapi/configuration.go、apps/manager/internal/configuration/orchestrator.go、apps/provisioner/internal/runtime/reconcile.go | POST /api/projects/{id}/runtime/sync 使用已保存配置，刷新模板、校验 PostgreSQL 主版本、校验 Compose、拉镜像、发布并重建服务。刷新失败时可复用当前版本，操作成功不一定代表版本有变化。 |
| 设置变更 | apps/provisioner/internal/runtime/reconcile.go、apps/provisioner/internal/projectfs/template.go | 使用项目记录的版本。普通修改不触发全量升级。Worker 参数从已安装的官方源码生成，清空后恢复该版本默认值。 |
| 密码轮换与备份 | apps/provisioner/internal/runtime/template.go、apps/provisioner/internal/dbbackup/point_check.go | 轮换读取项目 .manager-template/files。备份校验项目快照摘要与元数据的一致性。项目快照保留完整官方原文。 |
| 镜像 | .dockerignore | 排除离线测试样本与 SQL 构建输入，保留 Manager 自有的日志事件 Worker。 |

## 固定模板依赖迁移结果

原固定目录和旧版校验清单已移除。单机、HA 和构建工具共用 officialtemplate 的版本解析与文件集校验。旧项目的版本标签和缓存读取保持兼容。

- K3s 构建机从受信快照提取八个初始化脚本，并生成版本和逐文件摘要。标准离线包、阿里云和 SSH 发布沿用同一份输入。已有不可变 Secret 继续使用原有脚本，新版官方角色脚本与 Installer 的凭据配置分开。
- HA 应用检查和实验工具从显式选定的快照读取 Compose、SQL 和 Pooler，HA 初始化镜像使用同一组 SQL。备份 Docker 测试和指定本地模板的单机验收使用实际快照。
- tests/testdata/runtime 只用于离线渲染与模拟测试。包含非部署用途的占位文件与合成版本号，保留原有渲染兼容性基线。scripts/test-ha-stage-linux.sh 只读挂载该样本。
- 具体构建、校验和版本切换步骤见[官方模板与离线构建](../operations/official-template.md)。

## 已有单机项目的更新与恢复

1. 升级 Manager 和 Provisioner 后，在项目概览执行 **Update Supabase runtime**。即使版本号相同，也可修复旧流程遗漏的官方挂载文件。安排服务重启窗口。
2. 同步覆盖范围为 volumes 下的 api、logs、proxy、pooler、realtime、functions/main 和 functions/deno.jsonc。按路径和完整内容识别官方文件。项目快照须匹配上一次发布摘要。若快照缺失、损坏或已提前更新，还会比对校验通过的本机历史版本、早期内置版本的只读摘要和按上次配置生成的 Worker。发现无法确认来源的受管文件时，在写入前停止并报告冲突路径。请先另存自定义内容，核对官方来源后再处理冲突。其他函数目录、函数发布记录、数据库目录、Storage 和 snippets 不参与覆盖。升级时可补齐缺失的 roles.sql 和 privileges.sql，不改写已有脚本，不对已有库重跑初始化。
3. 在项目设置的 **Functions** 中配置 workerTimeoutMs（1000–3600000 毫秒）和 memoryLimitMb（16–4096 MB）。这是 Installer 的校验范围。留空使用官方默认值。配置针对单个 Worker，和容器总内存限制分开。自定义 main 或无法识别的官方声明会阻止不安全的参数改写。
4. 先写运行文件再更新项目快照。发布时及服务健康检查通过后，逐项复核运行文件与快照，包含未计划改写的文件。应用、复核或健康检查失败时，通过已有回退流程恢复文件、项目快照和上一代运行配置，并检查恢复后的服务。若检测到并发改动，停止覆盖并报告错误。该流程不提供断电时的跨文件事务，也不撤销数据库内已经执行的迁移。
5. 需要撤销一次已成功保存的参数变更时，填回旧值或清空并保存。当前没有添加任意历史版本选择器。K3s 使用独立的配置和部署路径。

## 移除后的实测范围

移出旧目录和清单后，用下载的 self-hosted/v0.8.7 校验过文件发布、Worker 参数覆盖、同名用户函数保留、三席 Compose 配置、离线 SQL 打包和 HA 实验输入。Linux 容器内的 HA 暂存测试、隔离 PostgreSQL 备份和旧库恢复演练通过。没有执行生产升级或整套公网云部署。

该发行版的初始化 SQL 已移除 `app.settings.jwt_secret`。针对本机恢复点，Docker 演练覆盖了未向数据库传入 JWT 密钥的新库、模拟历史设置的旧库和登记后同时存在两项证据的旧库。核验在隔离的物理副本中进行。详见[新旧数据库的恢复点](../operations/official-template.md#新旧数据库的恢复点)。

## 已有单机项目的身份迁移

Manager 启动时对本机和远程节点已应用的独立部署配置发起校验。HA 和 K3s 另见[数据库身份迁移与恢复边界](database-identity-upgrade.md)。Provisioner 复用恢复点的角色令牌与密钥组验证、数据库容器挂载检查和配置卷归属检查，在项目锁内完成迁移。备份和恢复路径不负责生成身份凭据。Docker 演练包括加密 Manager 数据库、鉴权 HTTP 接口、重复启动、错误绑定及已登记绑定丢失。操作说明见[核对 JWT 身份](../operations/local-recovery-points.md#核对-jwt-身份)。
