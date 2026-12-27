# 官方模板与离线构建

单机 Manager 通过 Provisioner 获取已审阅的官方稳定版，不需要手工准备下列文件。以下步骤适用于 K3s 构建机、HA 校验和需要真实运行时的集成测试。准备机需要项目指定的 Go 工具链。离线节点只读取已打包的文件。

## 选择发布快照

在可信的仓库根目录运行。命令从官方仓库读取指定稳定版本，在标准错误输出发行标签与 SHA-256，在标准输出返回缓存目录。首次下载需要网络。选择其他候选版本时，替换 `-ref self-hosted/vX.Y.Z` 并指定已有缓存。

```bash
SBI_TEMPLATE_SNAPSHOT=$(go run ./apps/provisioner/cmd/official-template -ref self-hosted/v0.8.7 -cache "$HOME/.cache/sbi/templates")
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

## Compose 同版本修复和回退演练

在 **Actions → Update Supabase runtime** 发起新的同步操作，即使标签相同也会检查挂载文件。Worker 的预期内容由官方源文件和后台配置生成。遇到 `runtime file conflict` 时操作会停止，请保留报错路径的本地副本并核对来源。不要用手工改写项目缓存的方式消除冲突。详见[更新与恢复](../audits/official-runtime-upgrade.md#已有单机项目的更新与恢复)。

演练需要可用的 Docker Compose、前述两个快照环境变量，以及本机镜像 `supabase/edge-runtime:v1.74.0`、`supabase/edge-runtime:v1.79.2`、`postgres:16` 和 `busybox:1.37.0`。Worker 启动需要访问 JSR。将 `SBI_LEGACY_WORKER` 指向归档的早期官方 main/index.ts，测试在启动容器前校验其完整摘要。该文件只用于复现历史安装，不参与打包。测试创建独立 Compose 项目，不发布端口，结束时清理自己的容器和卷。

```bash
SBI_DOCKER_TEMPLATE_TEST=1 SBI_LEGACY_WORKER=/path/to/archived/main/index.ts \
  go test -tags integration -count=1 -v -run '^TestDockerTemplateRepair$' ./apps/provisioner/internal/projectfs
```

## 新旧数据库的恢复点

self-hosted/v0.8.7 的初始化 SQL 只设置 JWT 有效期。Installer 在应用配置时登记数据库身份，不向 PostgreSQL 补写 JWT 明文。旧库的原有身份设置继续接受核验。Manager 在启动时检查本机或远程独立部署并自动迁移。HA 和 K3s 使用[各自的登记入口](../audits/database-identity-upgrade.md)。核验通过后，请创建并演练新的本机恢复点，无需重新应用配置。详见[核对 JWT 身份](local-recovery-points.md#核对-jwt-身份)。

## 发行清单与兼容边界

部署依据是 `apps/provisioner/internal/officialtemplate/releases.json`。命令行的 latest 只用于发现候选。构建机可用 `go run ./apps/provisioner/cmd/official-template -manifest` 从已选缓存导出标签、提交、文件和 SQL 摘要。审阅时还需对照官方 upgrades.json，核实各镜像索引、linux/amd64 和 linux/arm64 的平台清单与配置摘要，在清单中登记兼容路径。旧缓存缺少提交号时，仅在文件集与已审阅记录完全一致时复用。不得通过修改缓存元数据处理冲突。

- Compose 新装选择 v0.8.7，显式升级支持 v0.8.6 到 v0.8.7。已有其他版本保留日常配置能力。未知基线只报告受管文件差异，禁止自动覆盖。官方清单中提示的 Storage RLS 和 Edge Runtime 移除功能会触发检查。静态检查无法证明动态导入或远端依赖兼容，发布前仍须核验业务函数。回退使用原有代际补偿，不能据此推断任意数据库迁移可逆。
- 在 **Actions → Update Supabase runtime** 中分别选择 REST 与 Edge Runtime 或数据库与服务。REST 14.12 → 14.18、Edge Runtime 1.74.0 → 1.79.2 可用独立回执回退。只更新指定容器镜像，保留函数、变量和挂载。审批绑定数据库来源、当前任期、离线镜像、实例和整对 HPA。每次写入先记录 UID、资源版本和目标签名，再记录已确认的代际和实际签名。升级或回退后，绑定原始账本的 Worker 需要按新修订重新核验和授权。
- 集群四组件操作沿用审阅过的 PostgreSQL 17.6 构建、Auth、Storage 和 Realtime 镜像对。界面中的升级和回退都要先预览并复核管理员密码。允许有原始绑定的 V3 single、从它演进的双数据节点、双数据节点加独立见证，以及有完整演进回执的三数据节点。单节点须无复制连接。同步集群按登记的一条或两条流逐个核对 UID、TLS、系统号和 WAL 回放，见证节点还要通过投票成员和租约核验。更新顺序为逐个备库、主库、应用，回退按回执逆序执行，保留已确认写入。
- 已切主项目从当前任期读取写库、同步副本和数据目录，同时检查原始服务与凭据绑定。预览期间接管检查继续运行。执行时本机控制器保留唯一所有权，等待当前检查结束才进入独占维护。配对控制器还要以原任期、持有者和 Secret 资源版本登记维护，禁止超时夺权。操作结束须重验时间线、WAL 下限、同步连接和容器身份，成功后恢复原持有者。旧控制器未接入此协调协议、已进入选举或出现冲突时停止。不得通过停用控制器或改写任期绕过检查。
- 新装三数据节点会保存原始 UID。旧项目可执行 `v3.py bind-runtime --state DIR --authorize-cluster UID --kubeconfig FILE --inventory FILE --inventory-sha256 SHA256` 核对独立保管的 0600 安装清单，再加 `--apply` 仅补缺失的绑定。清单为 JSON，含 `identity`（恢复点的项目绑定）、`system`（数据库系统号字符串）和 `pins`。后者包含 `singleBinding`（安装时资源引用到 UID 的映射）、初始任期的 `receiverUIDs` 以及启用读副本时的 `readerKeysUID` 和 `readRouteUID`。缺少可信清单时停止。
- 异步读副本不计入同步流。按读节点、Pod、ReplicaSet、Deployment 和已缩容槽位逐项核查，撤流并排空在途只读请求后换版。恢复路由前复核系统号、时间线和延迟预算。以后重建的备库和读副本继承已确认的 PostgreSQL 版本。
- 已登记的 REST 和 Functions HPA 必须成对存在、正确绑定工作负载且没有外部控制器。升级、兼容回退及独立 REST/Edge 镜像更新会先验证审批范围，再在原 HPA 上暂时关闭上下两个缩放方向。保留副本数、指标、资源限制和对象 UID。每次切换前核对整对策略，并以当前 UID、资源版本和完整 spec 为写入前提。完成或已验证的补偿后恢复原策略。审批后配置变化、丢失写入回执或部分暂停时，不覆盖其他变更。检查 runtimeRelease 或 runtimeScaling 的阶段、原始行为、策略摘要和已确认步骤，逐项比对实际对象后再安排恢复。暂停未完全解除时不能报告成功。
- 旧离线节点只显示标签时，先在每台候选节点核实安装包与镜像来源。可在受信安装目录运行 `python3 -IB /opt/sbi/scripts/k3s/runtime_catalog.py`。它只为平台和 CRI 配置摘要匹配的镜像补充本地摘要别名，不拉取或覆盖镜像。等待 kubelet 更新清单后重新预览。缺失或冲突时停止，不要手工把未知镜像改成受信标签。
- 处于 applying、blocked 或 PATCH 结果不明时停止操作，保留日志和备份。逐项核对集群、数据库身份、同步副本、Deployment UID、代际、模板签名、镜像和最后确认步骤。不能确认时保持停用升级，禁止删除回执、重置任期、用旧卷覆盖新写入或将部分补偿标为成功。

## 需要独立迁移的变更

PostgreSQL 大版本、扩展不兼容或不可逆 schema 变更须另立迁移计划。先在新卷恢复联合备份并验证账号、租户对象和函数，再同步增量。记录停写时刻及最终 LSN，验证追平、业务校验和、同步副本与唯一写入口后才能切流。切流前可放弃新卷并恢复原入口。切流后如有新增写入，必须停写并验证反向同步或者前向修复。无法证明完整性时保持隔离，保留两侧卷和日志。
