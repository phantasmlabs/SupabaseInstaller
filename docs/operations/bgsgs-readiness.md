# BGSGS 上线前联合检查

**P0-61 · 正式部署 NO-GO。** 此检查只读，不提供发布授权。对应 BGSGS 的 docs/release-freeze-61.md 和 docs/audit/p0-61-freeze.json。冻结范围为 scripts/k3s 和 scripts/ha-lab 的本地内容，管理后台和其余安装器变更未纳入发布。摘要不能代替受审 Git 修订或正式签名。

首次上线没有 previous-revision，必须预演关闭 BGSGS 路径、恢复原网关、隔离时钟和外发并验证原 BGS。后续升级才可按上一修订回滚，每次切换均要同步时钟。调度安装使用 shared-bgsgs.md 中的 --require-recovery，保留 25 小时失败记录，按任务及分钟凭据核实中断。禁止在线使用 Docker 实验室的 fenced_exit.py。

放行前须实测目标环境的独立主机隔离、双入口系统函数持续负载、异地联合恢复、邮件与告警。生产收费与权威多人服务不在本次范围内。当前 system_edge.py 未接受 BGSGS_AUTHORITY_URL 和 BGSGS_AUTHORITY_PUBLIC。

## 平台负责人

1. 由受信运维入口核对集群 UID、namespace UID、operation 和当前版本。限制 kubectl 读取范围。使用 scripts/k3s/system_readiness.py 的 check(k, project, namespace, operation)，k 为绑定目标上下文、命名空间并返回 JSON 字节的读取函数。函数只查询 Service、节点和 Pod，不需要 Secret 内容。返回 active、readyNodes、integrationsBound。检查当前生效修订的 Edge、双时钟和 A/B 网关是否各在两个 Ready 节点运行。检查 DB、Auth、调度、告警、邮件密钥引用以及时钟和 Edge 的密钥版本是否匹配。节点标签和就绪状态不证明底层物理故障域独立，须另核实主机分布。密钥引用通过后仍须检查真实回执。
2. 确认候选与回滚版本并存时，宿主机、K3s、数据库连接池有可用余量。节点增加后检查实际放置，滚动更新结束后再次检查。副本同节点时暂停验收，先恢复冗余。不要以 Deployment 副本数替代节点检查。保留上一版本制品、签名、公钥和关联密钥。用 [系统函数手册](system-edge.md) 中的 retire、rollback、prune 管理旧版。回滚后核对时钟绑定和就绪状态。
3. 核对负载均衡器的 TLS、域名、证书轮换、实际请求探活、摘除时间、长连接和排空策略。分别验证网关单独退出、整个工作节点隔离、数据库计划切主、突然失去写主、DCS 单节点故障、同步副本全部离线、恢复稳定性和回切。只有确认旧主已隔离，才能接受新主写入。保留每次失败及连续成功样本。读恢复不代表写恢复。对未知提交结果按业务请求号对账。
4. 根据 shared-bgsgs.md 和 storage-consistency.md 验证 036 迁移、14 项调度（P0-60，核对分钟任务补偿凭据）、队列、异地基备与 WAL、对象版本、密钥和独立恢复环境。切换前后均检查原业务、私有频道、存储桶隔离、已确认存档和发奖凭据。异常时冻结发布，暂停相关外部副作用，按审批记录回滚应用，不覆盖共享库。
5. 记录平台和应用制品摘要、运行版本、故障窗口、值班人与回滚决策人。真实环境须有经批准的恢复时间、丢失窗口及容量目标，缺少目标或证据时保持待验。禁止把 Docker 同宿主双节点的测量结果当作生产承诺。

本机复验由 BGSGS 的 scripts/ha-system-edge.py 调用。运行 python3 -B -m unittest test_system_readiness 检查单节点、删除中网关、缺失告警引用、时钟密钥漂移和旧版本拒绝。联测专用 mailbox 地址和 hostAliases 不应带入部署。
