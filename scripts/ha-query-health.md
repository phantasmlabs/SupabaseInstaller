# PostgreSQL 查询诊断

在 PostgreSQL 15 及以上版本，使用已有的数据库连接配置，分别在主库和收到流量的备库执行。使用可读取统计信息的账号。

```sh
psql -X -f scripts/ha-query-health.sql
```

脚本设置只读事务和超时，不安装扩展，不重置统计，不收集 SQL 文本、JWT 或绑定值。结果包含表名和索引名，按内部运维数据处理。只读角色可见的统计信息可能有限。如果当前数据库没有启用可读取的 `pg_stat_statements`，仍然会报告正在执行的查询、等待和表索引统计。

对比同一节点负载前后的样本。先确认统计没有重置，再看同一查询 ID 的总耗时增量、执行次数增量和临时块写入量。慢查询排名仅包含累计耗时前 20 项。索引扫描次数为零不能单独作为删除索引的依据。库存等频繁更新的表可观察 `n_tup_hot_upd` 增量占 `n_tup_upd` 增量的比例，判断更新能否留在同一页并避免维护索引。

已有的 JSON 查询计划可在本地汇总。解析器只返回固定标签和数字，不连接数据库。原始计划可能含筛选条件等敏感数据，勿上传。

```sh
python3 scripts/ha-query-plan.py < plan.json
```

输入为 `psql -X -qAt` 输出的一个或多个 `EXPLAIN (FORMAT JSON)` 结果。未执行的计划缺少实际时间，报告值为 `null`。加 `ANALYZE` 会执行语句，仅限已审核的查询。根节点缓冲区统计包含子节点，不重复累加。`estimate_mismatches` 统计执行过且每轮实际行数与估计行数相差至少十倍的节点，分母下限为 1。对 LIMIT 子树，实际行数低于估计值的情形可能由提前结束扫描引起，统计时保守跳过。顺序扫描和估计偏差是排查线索，不能自动推断缺少索引。

## 商品订单演练

仅用于隔离的 5 万商品和 10 万订单实验数据，须在空闲主库重新初始化数据后、开始预热前运行。实验会以独占锁重写商品表，主备之间会传输 WAL。等备库追平后再发压。生产安装流程不会调用这段 SQL。

```sh
set -o pipefail
psql -X -qAt -f scripts/ha-lab/commerce-explain.sql | python3 scripts/ha-query-plan.py
psql -X -v sbi_commerce_lab=on -f scripts/ha-lab/commerce-optimize.sql
psql -X -qAt -f scripts/ha-lab/commerce-explain.sql | python3 scripts/ha-query-plan.py
```

两个计划依次检查分类末页与本人最近十笔订单，使用 `authenticated` 角色及合成用户的行级权限。原有分类、订单索引和接口保持不变。商品表按分类和编号聚簇，并为库存更新留出页内空间。该布局会随写入逐渐变化。复测基线时在实验库执行 `ALTER TABLE public.sbi_products RESET (fillfactor);` 与 `ALTER TABLE public.sbi_products SET WITHOUT CLUSTER;`，再重新装载未排序的初始数据。只重置参数无法恢复物理顺序。
