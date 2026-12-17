# 历史修复属性测试索引

基线 `8575c27`。按 `git log 8575c27 -i --grep='^fix'` 枚举 234 个提交。本次为其中 9 个提交的具体行为新增 7 个属性测试，另 225 个提交待映射。一个提交可能修复多个问题，表中命中仅代表列出行为。其他提交、尚未提交的代码、外部故障记录均未纳入。待映射项可能已有普通回归测试。

## 本地复现

```sh
go test -count=1 -run '^TestProperty' ./apps/manager/internal/configuration ./apps/provisioner/internal/render ./apps/provisioner/internal/runtime ./apps/provisioner/internal/functionlogs
```

四个包均通过。测试使用确定性枚举，未对无限输入域或并发执行进行形式化证明。

| TestProperty 后缀 | 输入域与断言 |
|---|---|
| ServiceVerification | 9 个业务服务和 5 个辅助服务的全部 16,384 种组合，轮换网关别名。忽略辅助服务且检测缺失网关 |
| R2Signing | 32 组旧区域提示及路径风格开关，R2 始终使用 HTTPS、路径风格和 auto 区域 |
| StorageMigration | 3 种后端、6 个字段变化的全部组合及正反方向，仅 R2 的单独区域变更免迁移 |
| MultilineEnv | 256 个 Latin-1 码点分别放置于首、中、尾，函数环境允许额外三个换行或制表控制字符 |
| SecretDiagnostics | 6 个密钥字段、11 种长度、重复出现的值，在轮换与协调失败消息中均不可原样泄露 |
| RateLimitRetryUTC | UTC−12 至 UTC+14 每 15 分钟一个偏移，跨年时间显示为正确 UTC 恢复时刻 |
| CursorFraming | 256 个游标标识符及尾随字节，往返保真，正反向查询均拒绝附加内容 |

## 提交清单

| 提交 | 原标题 | 本次新增属性 |
|---|---|---|
| `ecfcc65` | fix(storage): enforce auto region for Cloudflare R2 | R2Signing、StorageMigration |
| `1e0f809` | fix: recognize deployed function log paths and recover adapter health | 待映射 |
| `339a438` | fix(runtime): ignore function log collector in verification | ServiceVerification |
| `da17885` | fix(runtime): reuse verified template cache on sync | 待映射 |
| `5bd9083` | fix(runtime): report GitHub template rate limits | RateLimitRetryUTC |
| `a1c8ed5` | fix(config): normalize legacy upload limits | 待映射 |
| `d6fed0c` | fix(web): streamline function environment settings | 待映射 |
| `2a763ad` | fix(config): normalize legacy state before section updates | 待映射 |
| `d1eed98` | fix(logs): keep collector image local during sync | 待映射 |
| `a04ef7f` | fix(functions): allow multiline environment values | MultilineEnv |
| `50fbd45` | fix(logs): persist adapter report deduplication | 待映射 |
| `17139ef` | fix(logs): address final review findings | 待映射 |
| `464be5f` | fix(web): bound and drain function log updates | 待映射 |
| `72d6cf1` | fix(web): harden function log interactions | 待映射 |
| `259ddce` | fix(logs): make maintenance locking cancellable | 待映射 |
| `fcc5368` | fix(logs): bound and serialize store maintenance | 待映射 |
| `8680840` | fix(logs): coordinate snapshot publication lifecycle | 待映射 |
| `6bf827c` | fix(logs): coalesce consistent snapshot publication | 待映射 |
| `d15f570` | fix(logs): publish secure consistent read snapshots | 待映射 |
| `c959209` | fix(logs): harden query storage and health lifecycle | 待映射 |
| `7f53a41` | fix(logs): close health states and API coverage | 待映射 |
| `c3c77e8` | fix(logs): stop adapter timer on incompatibility | 待映射 |
| `e151c36` | fix(logs): harden event adapter compatibility | 待映射 |
| `e2b5fe4` | fix(logs): align event identity and runtime verification | 待映射 |
| `09d5359` | fix(logs): pin functions root identity | 待映射 |
| `fce99a9` | fix(logs): enforce collector limits and root identity | 待映射 |
| `6abd533` | fix(logs): preserve dropped event semantics | 待映射 |
| `6e65022` | fix(logs): harden collector ingestion boundaries | 待映射 |
| `2c42373` | fix(logs): harden dotenv redaction and maintenance errors | 待映射 |
| `1295296` | fix(logs): tighten store validation and redaction | 待映射 |
| `3a11e9f` | fix(logs): harden event attribution and cursors | CursorFraming（查询游标） |
| `53fc059` | fix(logs): reject trailing cursor data | CursorFraming |
| `86acb33` | fix(runtime): fetch official templates without codeload archives | 待映射 |
| `6ba802d` | fix(runtime): accept current official template archive size | 待映射 |
| `418e843` | fix(runtime): allow slow official template downloads | 待映射 |
| `9d8d4a3` | fix(runtime): accept legacy configuration during sync | 待映射 |
| `2548224` | fix(storage): render R2 HTTPS protocol | R2Signing |
| `e66a44a` | fix(config): close final contract audit gaps | 待映射 |
| `0cddf6c` | fix(config): require legacy Caddy migration | 待映射 |
| `4901f53` | fix(web): normalize legacy configuration defaults | 待映射 |
| `83c0ff8` | fix(web): complete hardened configuration consumers | 待映射 |
| `bfb68ab` | fix(config): tighten shared buffer validation | 待映射 |
| `4c7fe3a` | fix(config): enforce database connection budget | 待映射 |
| `447f493` | fix(runtime): recreate auth for auth site URL changes | 待映射 |
| `3c5d08a` | fix(config): align auth URL and JWT expiry | 待映射 |
| `eff3fbd` | fix(provisioner): redact asymmetric auth keys in diagnostics | SecretDiagnostics |
| `c688347` | fix(manager): allow opaque API key reveals | 待映射 |
| `e6672e3` | fix: guard enabling storage after disabled transition | 待映射 |
| `0397c93` | fix: reset invalid upload limits on storage changes | 待映射 |
| `861ce39` | fix: reject invalid raw upload limits | 待映射 |
| `4a71000` | fix: reject invalid wizard upload limits | 待映射 |
| `1f9db22` | fix: align wizard storage contracts | 待映射 |
| `ad513e8` | fix: apply persistent pooler configuration | 待映射 |
| `bbd4dbf` | fix: reject symlinked runtime generations | 待映射 |
| `5b49bc6` | fix: constrain runtime generation targets | 待映射 |
| `63f2e21` | fix: fail closed on missing runtime inputs | 待映射 |
| `acc3ebe` | fix: fail closed on corrupt runtime generation | 待映射 |
| `f7fad2c` | fix: guard non-empty storage transitions | 待映射 |
| `9ce0ae0` | fix: render compatible R2 storage settings | R2Signing（路径风格） |
| `2c634d4` | fix: validate storage and auth configuration dependencies | 待映射 |
| `3d0627b` | fix: recover from transient Docker health probes | 待映射 |
| `422af97` | fix: redact nginx proxy token diagnostics | 待映射 |
| `8b20a71` | fix: expose safe nginx proxy diagnostics | 待映射 |
| `3f14e42` | fix: bind diagnostics to request identity | 待映射 |
| `98433d0` | fix: gate runtime outcome on typed identity | 待映射 |
| `b8e0fb4` | fix: require complete diagnostic identity | 待映射 |
| `43758a0` | fix: tighten diagnostic route trust | 待映射 |
| `134c02f` | fix: persist trusted operational diagnostics | 待映射 |
| `88c83c5` | fix: reject legacy provisioner diagnostics | 待映射 |
| `dc0f0d9` | fix: redact cached provisioner diagnostics | 待映射 |
| `c82b315` | fix: redact archive entry write diagnostics | 待映射 |
| `4fd74cc` | fix: redact archive-derived function filesystem paths | 待映射 |
| `2aad340` | fix: classify only archive-controlled function failures | 待映射 |
| `0d92ff0` | fix: classify provisioner function diagnostics | 待映射 |
| `e73e1d5` | fix: redact provisioner archive and config diagnostics | 待映射 |
| `168eee5` | fix: return redacted provisioner operation diagnostics | 待映射 |
| `e5099b9` | fix: retain redacted rotation replay diagnostics | 待映射 |
| `5e6e106` | fix: preserve provisioner operation failure causes | 待映射 |
| `36d1c94` | fix: redact basic authorization diagnostics | 待映射 |
| `a798d58` | fix: preserve provisioner redactor output shape | 待映射 |
| `8da46e8` | fix: retain rotation health-check diagnostics | 待映射 |
| `17c9b44` | fix: restore stable functions env after rotation validation | 待映射 |
| `174bde5` | fix: retain password rotation restart failures | 待映射 |
| `11143e9` | fix: preserve password rotation diagnostics | 待映射 |
| `efe5cfd` | fix: clarify password rotation preparation failures | 待映射 |
| `db9c828` | fix: unify dashboard typography and controls | 待映射 |
| `51f0418` | fix: align edge functions dashboard copy | 待映射 |
| `c8c4f20` | fix: align dashboard layout spacing | 待映射 |
| `a7dd3b1` | fix: restore dashboard section spacing | 待映射 |
| `ed135da` | fix: centralize dashboard control typography | 待映射 |
| `0485cbf` | fix: keep deployment status inside dialog | 待映射 |
| `a38031b` | fix: keep deployment status inside dialog | 待映射 |
| `b129590` | fix: materialize edge function runtime directories | 待映射 |
| `141a249` | fix: handle explicit function zip directories | 待映射 |
| `70bf3ac` | fix: explain missing function entrypoint | 待映射 |
| `80738e7` | fix: accept project-wrapped function archives | 待映射 |
| `764af4d` | fix: normalize common function zip layouts | 待映射 |
| `c50b894` | fix: surface function deployment errors | 待映射 |
| `99a0058` | fix: track function deployment operations | 待映射 |
| `5ea25a5` | fix: align functions workspace layout | 待映射 |
| `3818ef5` | fix: serialize function operations during rollback | 待映射 |
| `979c208` | fix: preserve function deployment rollback outcome | 待映射 |
| `9862419` | fix: normalize managed TLS certificate names | 待映射 |
| `3180b87` | fix: reset wizard provider picker on auth disable | 待映射 |
| `22d76ec` | fix: stack wizard preset options | 待映射 |
| `d783da0` | fix: complete embedded server terminology | 待映射 |
| `3db3836` | fix: complete template server terminology | 待映射 |
| `ea4d759` | fix: complete surfaced server terminology | 待映射 |
| `d1e9dfc` | fix: finalize server terminology error paths | 待映射 |
| `2b6257e` | fix: complete operation server terminology | 待映射 |
| `9bc5cbd` | fix: complete server terminology migration | 待映射 |
| `d7909b3` | fix: complete server list terminology | 待映射 |
| `cb85e7b` | fix: complete server list interaction coverage | 待映射 |
| `fc5530b` | fix: preserve responsive wizard header layout | 待映射 |
| `ea34a0f` | fix: restore wizard site URL focus state | 待映射 |
| `4ba7328` | fix: improve shared state accessibility | 待映射 |
| `c4db1aa` | fix: align shared application layout contracts | 待映射 |
| `d012bd7` | fix: clear SMTP credentials when disabled | 待映射 |
| `e1ba86b` | fix: preserve identity availability status types | 待映射 |
| `53fd71b` | fix: reveal invalid infrastructure settings | 待映射 |
| `63e3d9b` | fix: keep realtime validation on review | 待映射 |
| `0e1c65d` | fix: clear SMTP secret when auth is disabled | 待映射 |
| `ab47a13` | fix: clear dynamic auth settings when disabled | 待映射 |
| `a06f319` | fix: preserve selected preset description contrast | 待映射 |
| `6bbfa34` | fix: honor reduced motion in project wizard | 待映射 |
| `ed879c0` | fix: link identity validation errors | 待映射 |
| `8b0e5cd` | fix: wait for project identity lookup | 待映射 |
| `7389f00` | fix: validate raw project slug availability | 待映射 |
| `32639f3` | fix: preserve nginx auth access across agent restarts | 待映射 |
| `8161056` | fix: enforce nginx auth permissions during install | 待映射 |
| `8baec76` | fix: repair studio auth permissions during project apply | 待映射 |
| `349d6c4` | fix: allow nginx to traverse studio auth path | 待映射 |
| `ef2586f` | fix: make studio auth directory readable by nginx | 待映射 |
| `d1d4f77` | fix: allow nginx workers to read studio credentials | 待映射 |
| `6b7252a` | fix: strip studio basic auth before proxying | 待映射 |
| `0d1889d` | fix: restart nginx proxy agent after installation | 待映射 |
| `5ea1d9a` | fix: protect managed Studio routes with configured credentials | 待映射 |
| `d08cc22` | fix: separate studio credentials from runtime secrets | 待映射 |
| `d11cd60` | fix: keep project sidebar in settings and sync studio URL | 待映射 |
| `64a8276` | fix: start auth template runtime service | 待映射 |
| `dbb1cee` | fix: refresh project health from runtime | 待映射 |
| `d25167c` | fix: reclaim orphaned configuration candidates | 待映射 |
| `2d13155` | fix: allow runtime to catch up to configuration revision | 待映射 |
| `b2c7da7` | fix: stop retrying stale configuration revisions | 待映射 |
| `fcca68e` | fix: log configuration reconciliation progress | 待映射 |
| `76614ec` | fix: make configuration reconciliation observable | 待映射 |
| `dbecc6c` | fix: retain reconcile diagnostics and outcome state | 待映射 |
| `8c8e8ec` | fix: recover stale configuration reservations | 待映射 |
| `b5e2e3e` | fix: make postgres bootstrap assets readable | 待映射 |
| `3687fdb` | fix: retain postgres bootstrap diagnostics | 待映射 |
| `7868698` | fix: reject incomplete postgres bootstrap | 待映射 |
| `130ac37` | fix: prefix project site URL with https | 待映射 |
| `86cff31` | fix: synchronize postgres service role passwords | 待映射 |
| `1c4e67d` | fix: reset stale postgres config volume on retry | 待映射 |
| `1e694e2` | fix: retain database startup diagnostics | 待映射 |
| `d8d4c22` | fix: preserve compose failure tail | 待映射 |
| `eabdd2e` | fix: report unhealthy runtime services | 待映射 |
| `52a3c9f` | fix: remove legacy postgres 15 runtime path | 待映射 |
| `17377d1` | fix: rebuild failed database bootstrap template | 待映射 |
| `91525a0` | fix: reset failed initial database bootstrap | 待映射 |
| `2170f70` | fix: reinitialize failed first database bootstrap | 待映射 |
| `c8f5665` | fix: repair interrupted database bootstrap on retry | 待映射 |
| `826c00a` | fix: clean failed runtimes and report health blockers | 待映射 |
| `cbfd904` | fix: avoid host port collisions during runtime creation | 待映射 |
| `7065553` | fix: log reconcile failure causes safely | 待映射 |
| `bfef6bd` | fix: allow provisioner to remove project-owned bind data | 待映射 |
| `ba8e14e` | fix: use manager project name for forced deletion | 待映射 |
| `f83378b` | fix: expose safe provisioner lifecycle diagnostics | 待映射 |
| `96512b5` | fix: force cleanup project resources when compose down fails | 待映射 |
| `96bf430` | fix: synchronously force delete projects | 待映射 |
| `59ef19b` | fix: tolerate optional postgres roles | 待映射 |
| `3d44987` | fix: tolerate optional postgres roles | 待映射 |
| `674b4f7` | fix: reuse project secrets on retry | 待映射 |
| `a188c2f` | fix: preserve auth settings during mailer migration | 待映射 |
| `d85d0d8` | fix: align email template row actions | 待映射 |
| `18309af` | fix: prevent email editor crash during migration | 待映射 |
| `7fdeeae` | fix: align email editor with source preview layout | 待映射 |
| `520a149` | fix: hydrate legacy mailer template editor | 待映射 |
| `9621b8e` | fix: restore authentication navigation and routes | 待映射 |
| `1422be9` | fix: keep email settings visible during config upgrade | 待映射 |
| `43047df` | fix: prevent legacy mailer config crash | 待映射 |
| `050ea05` | fix: harden email template editor state | 待映射 |
| `258db21` | fix: refresh authentication configuration after saves | 待映射 |
| `4d9ce76` | fix: describe authentication navigation drawer | 待映射 |
| `043bc93` | fix: complete authentication navigation routes | 待映射 |
| `393524b` | fix: add authentication workspace semantics | 待映射 |
| `b6c42f1` | fix durable configuration recovery and port reservations | 待映射 |
| `786ab34` | fix: keep rotation compensation retryable | 待映射 |
| `3582c27` | fix: close task10 recovery admission and config boundaries | 待映射 |
| `ec92c60` | fix: hydrate incomplete fresh project trees | 待映射 |
| `28e2dab` | fix: preserve rotation runtime outcome across HTTP errors | 待映射 |
| `bdec90b` | fix: close runtime recovery and admission boundaries | 待映射 |
| `3675e1d` | fix: match projects navigation exactly | 待映射 |
| `6efd8a5` | fix: align project navigation with canonical sections | 待映射 |
| `44cbc59` | fix: unify project navigation in global sidebar | 待映射 |
| `9059455` | fix: complete Task 9 responsive and route cleanup | 待映射 |
| `20deb35` | fix: close Task 9 interface migration findings | 待映射 |
| `ede1668` | fix: finalize configuration API contract and closures | 待映射 |
| `08478b2` | fix: harden configuration parity and service previews | 待映射 |
| `8201700` | fix: harden configuration revision and dependency flows | 待映射 |
| `092438b` | fix: complete project configuration workspace | 待映射 |
| `203ec9d` | fix: complete project configuration workspace | 待映射 |
| `8bfe0a3` | fix: close Round5 partial patch secret semantics | 待映射 |
| `8a8f595` | fix: require explicit update secret actions | 待映射 |
| `1228b35` | fix: make Round4 aggregate and port contracts authoritative | 待映射 |
| `60ae3c4` | fix: restrict create secrets to create-safe actions | 待映射 |
| `add061a` | fix: make Task 7 aggregate and allocations authoritative | 待映射 |
| `02f65a2` | fix: model redacted and editable configuration DTOs | 待映射 |
| `16cd2da` | fix: enforce service and storage closures | 待映射 |
| `0841220` | fix: close Task 7 create contract gaps | 待映射 |
| `5bcb974` | fix: rebuild configurable project wizard forms | 待映射 |
| `856fdee` | fix: harden Task 6 responsive shell and deletion flows | 待映射 |
| `8b30ba4` | fix: close Task 6 navigation and cache review findings | 待映射 |
| `fd653b1` | fix: close rotation publication and resume fencing gaps | 待映射 |
| `7c605fc` | fix: make configuration admission and rotation recoverable | 待映射 |
| `612d1d0` | fix: fence configuration rotation recovery | 待映射 |
| `fa20204` | fix: require secure password rotation input | 待映射 |
| `3565489` | fix: complete durable configuration rollback | 待映射 |
| `d0e4a72` | fix: harden configuration operations and secret rotation | 待映射 |
| `24205b0` | fix: harden reconcile topology and production chain | 待映射 |
| `733ffa5` | fix: harden reconcile candidate rollback and idempotency | 待映射 |
| `3347616` | fix: preserve legacy runtime rollback | 待映射 |
| `8412a92` | fix: harden runtime generation durability | 待映射 |
| `132df35` | fix: harden runtime migration and auth mappings | 待映射 |
| `afa77e8` | fix: publish runtime configs from stable project root | 待映射 |
| `c4886b0` | fix: harden version-aware runtime renderer | 待映射 |
| `c8d20be` | fix: harden typed runtime rendering and publication | 待映射 |
| `c101b87` | fix: derive creation secret markers server-side | 待映射 |
| `fa354c7` | fix: persist creation secret markers | 待映射 |
| `4e4e855` | fix: harden configuration persistence and migration | 待映射 |
| `452d8c3` | fix: redact project configuration secrets | 待映射 |
| `ac5b8de` | fix: enforce authoritative configuration validation | 待映射 |
| `d9acbaa` | fix: explain setup password requirements | 待映射 |
| `fca6d1a` | fix: harden real Supabase lifecycle acceptance | 待映射 |
