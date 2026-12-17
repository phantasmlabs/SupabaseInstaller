# P2 本机恢复点写入协调与身份核验

2026-12-13 · [操作手册](../../operations/local-recovery-points.md) · [上一轮对象和函数演练](2026-12-13-local-recovery-point-validation.md) · [路线图](../plans/2026-12-12-supabase-deployment-modes-ha-dr-roadmap.md)

## 本轮结论

本机文件后端的恢复点可以显式请求 PostgreSQL 元数据写入协调。默认数据库备份和未勾选的本机恢复点不会获取表锁。离线验证可另行要求 JWT 身份匹配。两项功能独立，原有恢复点不需要重写清单。

在 macOS 和 Docker Desktop 上使用随机测试目录、容器和卷。以下为同一次完整回归的记录。

| PostgreSQL 17 测试镜像 | 持锁时间 | 归档身份 | 本机恢复点用例总耗时 |
| --- | --- | --- | --- |
| `supabase/postgres:17.6.1.136` | 17,212 毫秒，含主动等待的 16 秒 | HS256 角色、数据库 JWT 设置和非对称密钥组均匹配 | 55.64 秒 |
| `public.ecr.aws/supabase/postgres:17.6.1.156` | 1,175 毫秒 | HS256 角色和数据库 JWT 设置匹配，未配置非对称密钥组 | 29.96 秒 |

用例总耗时包含建库、手工恢复点、错配演练、故障注入、协调恢复点、离线核验及清理。每份样本有 15 个文件、1 个 22 字节对象、1 个托管函数及其回滚版本。此数据不能推算生产 RPO、RTO 或高并发负载下的停写时长。

## 并发和故障

[隔离测试](../../../apps/provisioner/internal/dbbackup/storage_lock_integration_test.go)使用第二个 PostgreSQL 会话探测实际锁行为。连接只指向本轮创建的临时项目。测试执行期间未操作用户项目。

| 场景 | 观察结果 |
| --- | --- |
| 既有事务正在更新对象 | 申请锁超时，未发布目录。旧事务由测试主动回滚，随后验证写入可用 |
| 取得共享锁后读两张表、写业务表 | 对象和存储桶读取成功，对无关测试表的插入成功，探测事务回滚 |
| 共享锁内写对象和存储桶 | 两条更新都触发预设的 150 毫秒等待锁超时 |
| 采集耗时超过事务空闲上限 | 第一组特意等待 16 秒，3 秒一次的持锁检查维持了会话，后续探测仍受保护 |
| 备份采集失败、取消、终止临时锁会话 | 未发布目录，每次失败后均重新取得写锁并执行两表更新及回滚。会话丢失会取消采集 |
| 开始隔离数据库核验之前 | 两张源表已恢复写入，隔离验证不占用源表锁 |

[协调实现](../../../apps/provisioner/internal/dbbackup/storage_lock.go)限定本机 PostgreSQL 17 可写主库、当前容器和数据库系统标识。通过专用会话核对后端 PID 及两张表的授权锁，封存后再次检查并确认回滚。5 分钟上限由 PostgreSQL 事务超时和宿主机截止时间共同约束。本轮未等待完整 5 分钟，也未模拟宿主机断电。

## 恢复后的 JWT 身份

- 使用项目密钥生成逻辑和 v0.8.0 的实际环境渲染器，分别生成有效但互不匹配的密钥组。普通恢复点仍保留原有验证语义。要求身份核验时，另一套正确签名的令牌无法通过恢复库匹配，目标目录保持不存在。
- 移除源数据库与配置卷，移走源项目。复制两份加密归档、认证清单及独立保管的密钥。在无网络的临时 PostgreSQL 内匹配 `app.settings.jwt_secret`，验证旧版角色令牌，存在非对称材料时再验证公私钥和 ES256 角色签名。通过后才能提取明文资产。检查 CLI 输出未包含测试令牌及环境值。
- [单元测试](../../../apps/provisioner/internal/dbbackup/point_identity_test.go)覆盖错误角色、缺少或重复键、非对称组不完整、缺少证明、重复响应及前一次演练的响应。未启动 GoTrue、网关或真实客户端会话，没有验证完整用户登录和令牌刷新。

## 复测与兼容

```sh
go test -race -count=1 ./...
go vet -tags=integration ./...
go build ./...
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build ./apps/provisioner/cmd/provisioner ./apps/manager/cmd/manager
TMPDIR=/private/tmp make test-local-recovery-points test-database-backups
npm run test --workspace apps/web -- --run --maxWorkers=3 --minWorkers=1
npm run lint
npm run build
```

两版镜像的数据库基础备份、WAL 回放、对象读取、函数回滚前后 HTTP 调用和写满仓库故障回归均通过。Go 全仓竞态测试通过，Web 42 个测试文件共 441 项通过。安装预览沿用旧数据库任务和本机任务记录。迁移后启用协调的参数不可修改，重复提交、重启恢复、旧 Provisioner 降级及公开错误脱敏均有定向测试。

Playwright 以本机模拟接口核对默认未勾选、取消后重置、确认后请求内容和清单时长。页面在 390×844 和 1360×940 两种尺寸均无横向溢出。

## 未覆盖范围

仍需手工暂停上传、删除、覆盖、后台写入和宿主机文件写入。测试沿用 [FileBackend 测试方式](2026-12-13-local-recovery-point-validation.md)，对象表由测试脚本写入，扩展属性通过 Linux tmpfs 和 macOS 之间的测试桥传递。仍需原生 Ubuntu、完整 Storage HTTP 流量和多机故障域验证。Manager 中未下发的凭据、外部密钥、TLS、整实例异机重建和自动切换尚未纳入本轮交付。
