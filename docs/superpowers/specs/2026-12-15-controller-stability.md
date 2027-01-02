# 本地连续接管演练

[逐轮记录](2026-12-15-controller-stability.json) 中 finalSeries 标记最终连续批次。各组独立计数。耗时从开始隔离 A 到 B 完成补读并收到事件 21，包含检查时间，单位为秒。

| 场景 | 连续通过 | 最短 | 中位 | 最长 |
| --- | ---: | ---: | ---: | ---: |
| 整节点断网 extra01–10 | 10/10 | 46.858 | 48.220 | 52.641 |
| 先拒签再恢复 bad09–13 | 5/5 | 48.270 | 50.919 | 51.523 |

按[联合演练步骤](https://github.com/phantasmlabs/SupabaseInstaller/blob/f0a758164c84a0f6a0e2edf5d7e4aec969ef54fa/docs/operations/ha-lab.md#联合接管与-realtime-跨席迁移)分别重复执行 `make test-ha-whole-node` 和 `make test-ha-invalid-witness`，每次指定独立 HA_REPORT。最多同时运行两套集群，双集群期间暂停全量回归。最终批次只观察到 B 获得新授权，未观察到双写入口。旧主换卷只读回归，控制器停止后授权到期，入口关闭。Realtime 补齐事件，RLS 隔离检查通过。全部 31 次演练结束后按各自标签查询的容器、网络和卷均为空。

## 失败与边界

- 全程普通组 17/18，坏签名组 10/13。bad05 在注入前未能确认安全接管，原日志不足以定位具体条件。见证脚本现先连续两次确认 B 回放到稳定的主库刷盘位置，再固定位置，分项报告失败。断网后仍要求严格相等。
- 三集群与回归并跑期间，normal08 在断网前复制文件超时，bad07 升主确认不确定，控制器停止授权。bad08 与回归并跑时未在窗口内看到拒签日志。未证明这些超时的根因，未调整生产时限。
- 回归共 8/10。reg06 模拟进程未在 3 秒内确认启动，测试改为等待确认或进程退出，沿用 30 秒执行上限，单例连跑 20 次通过。reg07 认证模块变更期间出现 Go 方法缺失和前端路由不匹配。reg08–10 均通过，期间认证相关文件仍有变化，未锁定同一源码快照。
- 单机 Docker 共享宿主机，见证用本地隔离观察和故障前 WAL 快照。结果不覆盖物理断电、跨宿主机分区、压力测试或生产恢复时限。

## 每轮回归命令

最终三轮每轮通过 72 项 Python 测试、72 个含测试的 Go 包、615 项前端测试及 3 个包的定向竞态检查。

```sh
make test-lab-guards
go test -count=1 ./...
npm run test --workspace apps/web -- --run --maxWorkers=2 --minWorkers=1
go test -race -count=1 -tags=integration -run 'Whole|Distributed|WriterGrant|AgentGate|PowerWitness|TestTakeover' ./internal/hapgprimary ./internal/nodeapi ./apps/provisioner/internal/nodeagent
```
