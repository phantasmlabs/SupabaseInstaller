# V2 P2 · 从单机向 K3s 应用环境迁移数据

适用于 PostgreSQL 17 与可选的文件 Storage → S3 迁移。仅增加应用节点、仍使用原数据库和对象存储时，无需复制数据。此操作将写入位置迁至独立数据环境，K3s 承载 PostgREST 和 Functions，数据库运行位置与复制拓扑由站点管理。

**需要停写窗口。** 对象预复制时源站继续服务。随后站点适配程序关闭入口、排空写入并隔离源库。停写一直持续到最终对象封存、数据库物理复制、验证、交接和切流完成。窗口包括 stage 与 commit 之间的人工确认时间。没有可靠的外部写入隔离时，不得执行迁移。

## 准备

1. 按[原切换协议](ha-cutover.md)准备受保护的绝对路径计划、站点适配器、源库复制服务、目标环境和独占状态目录。方向只允许 `to-cluster`。首次执行使用空目录。按[数据库复制要求](ha-postgres-migration.md)准备工具版本、空间、密钥和卷。涉及对象时另备[Storage 计划](ha-storage-migration.md)，仅无 Storage 租户时允许 `storage: null`。
2. 站点适配器必须核实计划指定的真实源库、目标库、业务地址与签名材料，并将部署绑定到下述 K3s 目标。可复用[站点适配器](ha-site.md)和[外部授权守卫](ha-migration-guard.md)，但需由站点配置专用的目标启动单元、流量入口和持久化写入隔离。目标必须能在 `start` 根据本次 clone 启动隔离数据环境并发布应用，验证唯一写主、目标 Service 到实际数据库的对应关系、签名、对象和 WAL 边界。目标在切流前仍应对外隔离。不能直接启动归档副本。禁止把一个仅返回健康结果的脚本充当站点适配器。
3. 按 [K3s 部署手册](k3s.md)预建独占命名空间和不可变 Secret，提前导入镜像。此时不需要 Pod 就绪。JWT 密钥的原始字节 SHA-256 应等于计划 signingSHA256，不能附带换行。数据库 URI 需使用目标认证账号、密码、单一主机、/postgres、sslmode=verify-full 和 sslrootcert=/etc/pg-ca.crt，另允许 connect_timeout。--target-host 填小写目标主机名或 IPv4 地址，不含端口。运维 kubeconfig 需能读取指定命名空间、Secret、Deployment、Service 和函数 ConfigMap。迁移检查只读 Kubernetes 资源，不会直接修改业务凭据或入口。
4. 从独立核准的计划清单获取规范 JSON 的 SHA-256，确认专用命名空间、目标地址和租户归属之后，由运维管理员在目标集群登记该摘要。示例不允许覆盖已有不同的登记。

```bash
cfg=/etc/rancher/k3s/k3s.yaml
kubectl --kubeconfig "$cfg" annotate namespace shop-private \
  "supabase-manager.io/migration-plan=$APPROVED_PLAN_SHA256"
```

## 运行

在同一台受控 Linux 管理机使用 Python 3.10+ 和可信 kubectl。示例中的目录、站点适配器、目标名称和项目 ID 均需替换。

```bash
umask 077
install -d -m 0700 /secure/shop-migration-01
move=(./scripts/install-supabase-node.sh k3s migrate)
common=(--state /secure/shop-migration-01 --plan /secure/shop-plan.json \
  --adapter /secure/shop-site --confirm shop-id)
target=(--kubeconfig "$cfg" --namespace shop-private --name shop \
  --secret shop-db-v1 --target-host writer.private.example)
"${move[@]}" stage "${common[@]}" "${target[@]}"
"${move[@]}" status --state /secure/shop-migration-01
# 核实 ready、源站隔离、目标健康、WAL 和对象边界之后再执行
"${move[@]}" commit "${common[@]}" "${target[@]}"
```

- stage 在开始、停写和启动前核对命名空间登记、UID、目标凭据身份、签名和 TLS 设置。启动成功后检查两项工作负载的实际副本、就绪状态、版本、Secret 引用、私网 Service 选择器和函数源码。将资源 UID 与配置摘要写入迁移检查点。不会输出 Secret、完整 URI 或 kubeconfig。
- commit 在写权限交接前和实际切流前再次验证就绪与绑定。禁止迁移时并行发布、扩缩容或轮换凭据。状态锁只保护本地检查点，外部 CAS 与站点独占仍由适配器负责。Kubernetes 资源检查不能替代真实的数据库和入口验证。
- 进程中断时先查 status，再以相同参数恢复。数据库部分副本保持隔离。出现 `ready` 或更早阶段失败时，可执行 `"${move[@]}" abort "${common[@]}"`。即使 Kubernetes 不可达，也只在站点确认目标隔离和业务写入安全、已封存对象撤销后才恢复源站。不能直接重开旧入口。
- 从 `handoff` 开始禁止 abort。若交接响应丢失或切流后健康验证失败，保留现场和旧主隔离，恢复原绑定下的目标服务，再重试 commit。若目标资源被重建导致 UID 变化，应按事故恢复流程重新核验与交接，不能编辑检查点跳过绑定。不得把应用版本回滚当作数据库回切。已接收新写入的目标退回单机需要新的反向迁移计划。
- 通用 ha-cutover 与此入口的状态绑定不同，不可交叉续跑。status 只读本地检查点，不能证明当前网站可用。

## 本地验证

```bash
python3 -B scripts/k3s/test_migration.py
python3 -I -B scripts/test-ha-cutover.py
```

测试使用独立临时状态目录、模拟 K3s 资源、复制回执和站点围栏，覆盖就绪失败恢复、身份漂移、跨入口拒绝、交接前撤销和交接后前向恢复。未对真实站点执行复制或切流。
