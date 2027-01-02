# HA 读取路由的不变量与反例

## 网关选择

[属性测试](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/internal/haappgateway/read_invariant_test.go)读取生产渲染器输出的 Envoy JSON。模型以网关规范化后的路径和请求头为输入，路径不含查询字符串。模型假设正则全值匹配、各请求头条件取交集、路由按顺序选第一条。重复请求头的合并、上游代理重写和客户端自行提供的重试控制字段不在模型内。

记表路径匹配为 P，方法为 GET 或 HEAD 为 M，显式选择 `eventual` 为 E，存在方法覆盖头为 O。只读路由的条件为 `P ∧ M ∧ E ∧ ¬O`。对 REST 前缀内的请求，这四项全部满足时第一条路由匹配。任一项不满足，首条失败且紧随的通用 REST 前缀匹配。故 POST、RPC 调用、普通读以及带方法覆盖头的请求不会选到只读集群。此结论只涉及路由选择，不保证 HTTP 请求必定成功。

穷举 11 个路径后缀、11 种方法、5 个一致性头值及覆盖头有无，共 1,210 组，只有 6 组可选读备。另用独立的逐字节标识符判断与实际路径正则做模糊测试。样本穷举的范围限于该笛卡尔积。

## 数据库入场条件

[事务检查函数](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/internal/hapgseed/read_guard.sql)以收到的 WAL 消息为观测点。设 `K = max(latest_end_lsn, flushed_lsn)`，`R = replay_lsn`，F 表示最近一次事务回放时间在允许窗口内。在角色、只读事务、复制连接、心跳与暂停状态等前置条件成立时，入场仍要求

```text
K − R ≤ 262144 ∧ (R ≥ K ∨ F)
```

将差距划分为三段即可验证全部数值情形。差距大于 262144 时首项失败。差距在 1 至 262144 之间时必须满足 F。差距非正时第二项直接成立，因此已追平的空闲备库无需最近发生过事务。SQL 外层的 `IS NOT TRUE` 同时拒绝假值和未知值。该推导针对一次采样，未证明 PostgreSQL 执行期间的时序性质。真实复制的暂停、恢复、超时和升主测试见 [TestLiveReadGuard](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/internal/hapgseed/read_guard_live_test.go)。

## 不能由以上条件推出的保证

- **写后可见与会话单调读。** 同一笔订单已在 B 回放，C 仍落后 1 KiB，两者心跳正常且刚回放过事务。两者均可通过检查。第一次查询落在 B 能看见订单，下一次落在 C 可能看不见。下单确认、权限变更后读取应保持默认主库路径。
- **结果返回时最多落后 5 秒。** 在 t=0 通过检查并建立查询快照，t=1 主库提交更新，查询在 t=8 返回。即使复制一直正常，这份快照也可缺少 7 秒前的更新。心跳阈值只能约束入场时看到的样本。
- **主库一定兜底成功。** 读备不可用且主库同时过载时，即便请求允许回退，也可能收到 503。成功请求的延迟需与失败率一起解释。

## 复查

```sh
go test ./internal/haappgateway -run 'Read.*Invariant' -count=1
go test ./internal/haappgateway -run '^$' -fuzz '^FuzzReadRelationInvariant$' -fuzztime=3s -parallel=1
```

## 并发预算

[配置测试](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/internal/haappgateway/overload_test.go)枚举 1 到 300 个端点，覆盖网关允许的三席、每席最多 100 个常规 REST 副本。令 n 为该组配置端点数，k = min(n, 3)。常规组的活动请求、排队、重试预算分别为 12k、4k、0。只读组默认预算为 20k、8k、k。三席逐席网关且本席业务池至少为 8 时，[单独的配置测试](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/internal/haappgateway/burst_test.go)验证只读组预算为 120、72、3，总准入量为 129 至 168。因 1 ≤ k ≤ 3，常规组单优先级活动请求上限为 36，只读组默认不超过 60，扩大后不超过 120。只读组最多每席一个端点，后备主库不重复参与 k 的计算。配置测试还检查了旧网关可检查和停止，新启动必须使用新配置。

上述数字约束单个 Envoy 的配置。三台网关可同时服务，且两个集群的额度彼此独立。反例是备库同时暂停时，只读流量可能与默认流量一起到达同一写入池，所以无法由 36 推出主库的总并发上限。连接池排队、流量偏斜和探测时序也使客户端并发与网关活动请求数无法一一对应。
