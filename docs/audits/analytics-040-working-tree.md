# analytics-040 工作区规划复审

基线为 bgsgs/analytics-040 的 74b91aab 加本次检查时磁盘上的修改、新文件和删除。只评估当前目录，未从其他分支补入功能。上一份跨分支报告不用于本次判定。范围为 [PRD 第 72、109–111 节及阶段清单](../../Docs/Supabase%20Self-hosted%20Web%20Installer%20%26%20Manager%20PRD.md)、[双模式路线](../superpowers/plans/2026-12-12-supabase-deployment-modes-ha-dr-roadmap.md)、[HA 分项](../superpowers/plans/2026-12-13-ha-parallel-delivery.md)、12 月 15 日两项专项和 [V3 计划](../superpowers/plans/2026-12-17-v3-elastic.md)。按功能核查，未逐条重演历史开发任务。

## 一、仍有开发缺口

| 规划 | 当前能力和证据 | 还要补什么 |
|---|---|---|
| [共享 Studio S01–S22](../superpowers/plans/2026-12-15-shared-studio.md) | 22 项均未勾选。ServicesSection.tsx 有项目 Studio 与 Meta 依赖，未找到共享实例的项目路由与授权实现 | 先做双项目同名数据隔离基线，再做项目会话、请求路由、按项目访问 Meta、迁移和回退。22 项中也含验证和发布任务 |
| PRD §72、§111 通用 Docker 日志 | httpapi/functions.go 有函数日志，LifecycleActions.tsx 有容器日志清理，ServicesSection 有 Logflare 和 Vector 开关 | 未找到 Manager 中面向 Auth、DB 等任意服务的日志选择、搜索和实时跟随入口及对应 API |
| PRD 服务管理及 §111 单服务操作 | ServiceTable.tsx 显示启用状态，projects.go 控制项目生命周期，配置应用会触发重建 | 未找到独立选择某个服务重启或重建并查看执行结果的通用操作 |
| PRD 第五阶段配置导入导出 | configuration.go 支持读取和分区 PATCH，恢复包与 HA 策略可单独导出 | 未找到完整项目配置文件的导出、导入校验及应用入口。不能用备份恢复代替这项 |

## 二、部分实现或依赖现场接入

| 范围 | 已有 | 边界 |
|---|---|---|
| 双模式 P3–P4 与 P6.2–6.3 | 三席证书重载、仲裁、隔离检查、旧主重建、双向迁移、无源站恢复编排；见 [联合重载](../operations/ha-joint-reload.md)、[切换工具](../operations/ha-cutover.md) | 支持专用 Nginx/systemd 适配器。目标站点仍需接通外部写隔离、密钥、负载均衡与流量切换。未确认现场适配前不能归为纯验收 |
| HA 备份和远端恢复 | Manager 有备份策略，远端 Agent 有本地仓库 | [HA 策略](../operations/ha-delivery.md)需部署到备份机。远端恢复点在节点本地离线恢复，不开放远程 restore-copy，属于当前明确边界 |
| V3 P3 升配 | 有资源调整、受控迁移和回退 | 计划限定 HA 模板，未接云主机规格变更。云端自动升配不属于本期验收 |
| 官方升级 | 按标签缓存和固定快照、显式同步、失败恢复 | 未提供任意历史版本选择、跨文件断电事务或已执行 SQL 逆迁移。版本固定已有实现，以上属于额外边界 |
| 社交网关 | 单机共享网关、双网关和 K3s 路径 | 原计划每项目独立容器已调整为共享部署，不计为当前必补。跨主机接管依赖仲裁和独占存储 |
| BGSGS | system_database.py 和 shared-bgsgs.md 选择 shared-040.psql | bgsgs-readiness.md 第 4 项仍写 036。先统一验收版本并核验外部制品、摘要和调度清单。没有证据证明真实环境已应用 040 |

## 三、已有实现，主要剩验收

| 项目 | 代码或已有记录 | 剩余验收 |
|---|---|---|
| P0–P1 单机及远程管理 | 安装脚本、nodes.go、projects.go、配置与节点路由 | 旧 Ubuntu 原参数升级，检查容器、端口、凭据与卷，断开单节点确认其他项目正常 |
| P2 备份、WAL、恢复点 | dbbackup、backup_identity.go、dbidentity、hapgprimary/signing、K3s 备份与恢复 | 持续写入下异地断连追赶，新旧库及密钥匹配，恢复后对象、函数、用户和业务对账 |
| 四渠道登录 | internal/social、socialedge、SocialProviders 和[发布清单](../operations/social-login-release.md) | 微信真实扫码和 Session、微博权限和回调、支付宝 open_id、淘宝用户标识，核对 RLS 和故障时回调。计划 8/15 是验收口径 |
| V3 P0–P2 | metrics、pool、failover、reads、KEDA、ESS 相关脚本和测试 | 真实连接上限、同步副本丢失、读池滞后摘流及回流、持续压力下伸缩和费用上限 |
| V3 P3–P4 | move、evolve、SSH 部署及历史 Docker 演练 | 真机 SSH/systemd、中断续跑、大库迁移与回切，核对新增写入和凭据连续性 |
| 双模式 P5 及 V3 P5 | 多副本、函数滚动发布、商城短测、恢复演练 | 跨宿主失去最大故障域、Manager 离线、网络分区与旧主返回，持续负载下测 P95/P99、单位成本、RPO/RTO。P5 本身是验收阶段 |
| 本地新增模板和函数能力 | [模板审计](official-runtime-upgrade.md)、[数据库身份](database-identity-upgrade.md)、FunctionsPage 接入 BatchDeploy，含 ZIP 名称校验与逐项结果 | 真实存量自定义文件保留、升级失败回退、批量部分失败及重试、跨节点制品一致性。集群批量发布仍受每函数 16 KiB TypeScript 源码限制 |

本目录未发现 CAPTCHA 管理页面、凭据测试接口或运行时配置实现。当前查阅的规划没有将 Turnstile/hCaptcha 单列为交付项，因此不计入上述四项。没有逐家验证所有官方 OAuth 提供方，也未验证每种云上适配器。

## 四、复验

- Go 使用 go test -count=1，Manager 的 httpapi、configuration，Provisioner 的 compose、dbbackup、projectfs、officialtemplate、runtime，以及 contracts、hapgprimary、social、socialedge 共 11 包通过。dbidentity 无独立测试文件。未将环境开关控制的集成测试视为已跑。
- scripts/k3s 下 test_v3*.py 共 169 项，168 通过，Docker 连接复用跳过。test_supabase_sql、test_system_readiness、test_project_scaling、test_starter_controller、test_standard_gateway、test_worker_bundle 另 44 项通过。
- Web 范围为 FunctionsPage、SignInProvidersPage 和 features/ha。首次组合 264/265 通过。SSHDeploy.test.tsx 第 38 行查询匹配两个文件输入框，单文件复跑 9/9 通过。
- 同范围增加 --no-file-parallelism 后 36 个文件、265 项全部通过。首次并行失败原因未定位，保留为测试稳定性问题。未进行生产变更、真实云演练或公网授权。
