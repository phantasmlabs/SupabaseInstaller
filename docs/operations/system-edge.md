# Standard Elastic HA · BGSGS 系统函数

仅供受信任的平台运维使用。入口为 scripts/k3s/system_edge.py，未向普通项目 API、Agent、Dashboard 或用户函数开放。使用标准网关的安装才能接入。部署前确认本项目没有名为 bgsgs 的普通函数，保留该路径，禁止租户管理系统工作负载、网关标签、Secret 或签名信任根。旧网关未同步期间不要发送玩家流量。

## 前置条件

- 从可信安装记录核对 kubectl context、命名空间、项目名与 32 位十六进制安装 operation。操作员须有该命名空间受控的发布权限。程序会核对已有 functions Service、Secret 及发布资源的 supabase-manager.io/elastic-install 注解。不要以调用者自带公钥建立信任。为每套环境单独保存受管 RSA 公钥，构建私钥留在独立签名端。
- 节点预置受控镜像 supabase/edge-runtime:v1.74.0 和 busybox:1.37.0，启用 NetworkPolicy 执行。保持镜像标签内容固定，另行校对镜像摘要。常规函数仍走 workloads.py 的 16 KiB 合计限制。签名包由 BGSGS 的 native:system:package 生成，含 manifest.json、manifest.sig、bgsgs.eszip。按安装 ID、版本、运行时、字节数和 SHA-256 复核。
- 单独创建不可变 Opaque Secret，命名为 `<project>-sys-bgsgs-key-<revision>`，带上述安装注解。必需字段为 HA_EDGE_JWT_SECRET、SUPABASE_URL、SUPABASE_ANON_KEY、SUPABASE_SERVICE_ROLE_KEY、BGSGS_DATABASE_URL。前者为平台现有 43 字符验签材料，数据库使用 bgsgs_edge 私网最小权限连接。EC 验签可追加 HA_EDGE_EC_PUBLIC 和 HA_EDGE_EC_PREVIOUS。业务可选项见 OPTIONAL。禁止共享普通函数的环境变量或把凭据随包分发。轮换时使用新名字，禁止删除重建同名 Secret。
- 每版两个副本，预留新旧并存容量和连接。每份 ESZip 上限 8 MiB，按 512 KiB 拆分为不可变 ConfigMap。初始化容器拼装并校验摘要，主容器只读挂载。仅允许同命名空间的本次安装 A/B 网关进入 9000。项目已有其他 NetworkPolicy 时检查规则并集。

## 操作

先在隔离集群设置下列变量。首次 EXPECTED 为 none，之后取稳定 Service 的 supabase-manager.io/system-revision 注解。PK 为平台预置公钥路径。

```sh
release_system_edge() {
  python3 -B scripts/k3s/system_edge.py "$1" --context "$CTX" --namespace "$NS" \
    --project "$PROJECT" --operation "$OP" --public-key "$PK" \
    --package "$PACKAGE" --secret "$SECRET_NAME" --expected "$EXPECTED"
}
release_system_edge stage
# 核对输出、Pod、资源和当前版本，确认后执行
release_system_edge activate
```

stage 会运行实际 ESZip 启动探针，不改变 Service。activate 也执行相同校验，首次创建稳定 ClusterIP Service，之后对 resourceVersion 做条件更新切换 selector。首次安装后执行 Standard HA 的 Sync gateways，让两个网关识别新 Service。后续版本沿用同一地址。保留网关 apikey 和运行时 JWT 验证。OPTIONS 只处理浏览器预检。普通函数不会在系统上游异常时接管流量。

从两个入口检查 X-SBI-Revision、玩家登录和读写。切换有端点传播时间，进行中的请求可能使用旧版本，不要自动重放写入。若失败，把 PACKAGE 和 SECRET_NAME 改回上一个版本，EXPECTED 设为现役版本，再执行 `release_system_edge rollback`。仅接受上一修订，重新验证签名、原凭据引用及副本。旧密钥已失效时应重新签发兼容版本，禁止恢复已撤销凭据。

## P0-58 连接与资源治理

仅对 BGSGS 系统函数生效。要求集群接受 Service 的 PreferSameNode，部署前用服务端 dry-run 验证，部署后检查 EndpointSlice 的 hints.forNodes 以及各入口实测。每个网关节点上都要有同版本就绪副本。该偏好允许没有本地端点时跨节点，不保证所有代理实现都遵守。网关连接上游限时 1 秒，禁止对 POST 自动重放。负载均衡仍要独立检查两个入口并摘除故障节点。

- 启动探针加载 ESZip。就绪探针每 2 秒从主分发器进入实际 worker，GET /ready 要求当前数据库可写且存在业务 schema，限时 1 秒，连续 2 次失败摘除、连续 2 次成功接回。存活探针仅检查进程，数据库中断不重启整批 Pod。旧包必须先补齐该探针。内部探针不返回业务信息。
- 每个 Pod 请求 256 MiB，限制 512 MiB，最多 2 个 worker。BGSGS_DB_POOL 仅接受 1 或 2，默认 2。双副本稳态上限 1024 MiB，常规连接按 8 个预留，叠加旧池排空按 16 个估算。新旧版本同时存在时分别为 2048 MiB、16 和 32 个。需另计运行时暂存、系统组件、普通项目、其他连接池及故障冗余。配额针对单一安装的系统函数，无法替代集群及数据库硬限额。
- 同一项目发布互斥使用不可变 ConfigMap 锁。若发布进程意外退出，先确认没有执行中的操作，核对集群身份、owner、Service 修订、Deployment 和端点后人工清理孤锁。不要直接覆盖锁。若安装器超时或连接丢失，先读回状态再操作。
- 在切换后同步 system_clock，验证两个入口和真实业务，再将 PACKAGE、SECRET_NAME 指向待退役版本、EXPECTED 指向当前活动修订，执行 `release_system_edge retire`。活动版本不足两份可用副本时拒绝。等待旧 Pod 消失后再发布第三个版本。零副本的上一版本仍可使用 rollback，安装器将先校验不可变内容、恢复副本并等待就绪，再切换 Service。切换后再次同步时钟。
- 仅在回滚窗口结束且有外部签名包备份时，用上述相同目标执行 `release_system_edge prune`。只清理已缩为零、无 Pod、非活动且不属于上一修订的签名版本。删除该版本的 Deployment 及经校验的分片和分发器 ConfigMap，保留服务、密钥、数据库和外部签名包。超时后重新核对剩余对象。不要删除共享 Secret。旧分发器生成的修订标识不同，升级前应保留原安装工具和清单核对旧资源。
- 只读验收见 [上线检查](bgsgs-readiness.md)。在 scripts/k3s 下运行 `python3 -B -m unittest test_system_edge test_system_clock test_system_readiness test_standard_gateway test_workloads`。本机故障、发布和全平台回归记录见 BGSGS 的 docs/connection-governance-58.md。
