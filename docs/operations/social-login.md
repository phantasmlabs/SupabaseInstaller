# 第三方网站登录

单机开发版已通过隔离容器启动和重启检查。抖音已通过真实账号授权和公网回调验证，登录后可以看到头像和用户信息。其余渠道的资料回传仍待实测。同一台 Manager 的项目共用独立的 oauth-gateway 容器。项目凭据按项目 ID 和平台加密保存在 Manager 中。网关通过专用 Unix 套接字获取当前启用渠道的配置，不挂载 Manager 数据库、主密钥或 Docker 套接字。GoTrue 使用单独生成的 OAuth 客户端凭据。

## X 与 Twitter

Supabase Auth v2.200.0 使用两套独立配置。X OAuth 2.0 对应 `provider=x` 和 `GOTRUE_EXTERNAL_X_*`，旧 Twitter 对应 `provider=twitter` 和 `GOTRUE_EXTERNAL_TWITTER_*`。两者均使用项目的 `/auth/v1/callback`，无需独立网关。旧版 Manager 曾把 Twitter 显示为 X OAuth 2.0。升级后原有记录仍归 Twitter，避免在不确认凭据类型的情况下切换协议。

在独立部署中，如果 Twitter 已启用且 X 尚未配置，进入 Sign In / Providers → review X settings。确认旧表单里填写的是 OAuth 2.0 Client ID 和 Client Secret 后，选择 Use saved credentials for X 并确认。系统会为 X 重新加密凭据、停用 Twitter 并重建 Auth，保留原来的 Twitter 凭据。需要继续使用 Twitter OAuth 1.0a 时，请在 X 表单单独填写新凭据。管理员也可在独立 Manager 容器内运行 `/usr/local/bin/manager correct-x-oauth PROJECT_ID APPLIED_REVISION --confirm-oauth2`，使用相同的配置操作。已有 X 配置、版本过期或配置尚未成功应用时，系统拒绝切换。

应用时 Provisioner 会比对 Auth 容器中各内置 OAuth 提供商的启用状态、客户端 ID 和密钥。验证 X 时请检查 `/auth/v1/authorize?provider=x` 的授权跳转、回调地址以及既有用户的身份关联。[Auth v2.200.0 的 settings 接口](https://github.com/supabase/auth/blob/v2.200.0/internal/api/settings.go) 未返回 x 字段。

v2.200.0 的 `/auth/v1/settings` 没有单独列出 X。可请求项目的 `/auth/v1/authorize?provider=x`，关闭自动跟随重定向，确认返回 302 且目标是 `https://x.com/i/oauth2/authorize`，并核对目标参数中的回调地址。不要记录完整授权 URL 或 state。302 只验证发起授权，完整验收还需真实用户完成授权并返回应用。

## 单机安装和升级

单机版默认复用各项目的 HTTPS API 域名。用户仍从业务应用发起登录，无需另建登录域名或配置网关端口。项目须使用受管 Nginx，且浏览器、第三方平台和 Auth 容器都能通过公网 HTTPS 访问此域名。GoTrue 会拒绝私网 token URL。安装器不申请证书或修改 DNS。

1. 在 Ubuntu 仓库根目录运行安装器。升级时保留原有安装参数，安排维护窗口，更新可能重启服务。

```sh
sudo ./scripts/install-supabase-manager.sh --mode standalone --non-interactive \
  --public-origin https://manager.example.com \
  --certificate-file /etc/nginx/ssl/cloudflare-origin.pem \
  --certificate-key-file /etc/nginx/ssl/cloudflare-origin.key
```

2. 安装器自动加载 `deploy/docker-compose.social.yml`，网关默认监听 `127.0.0.1:18081`。网关健康后，代理 Agent 为新项目和已启用的受管站点配置 `/oauth/v1/{provider}/` 下的 authorize、callback、token 和 userinfo 路由。自管反向代理及旧 Caddy 站点不在自动配置范围内。
3. 在 Authentication → Sign In / Providers → Third-Party Auth 选择渠道。复制显示的回调地址到第三方开放平台，填写凭据并启用。保存时 Manager 自动配置 GoTrue。变更项目域名后，在第三方平台更新回调并重新保存渠道。GoTrue 自己的回调仍是项目的 `/auth/v1/callback`，业务应用的跳转地址仍需在 Supabase 允许列表中。

已有 `SOCIAL_GATEWAY_ORIGIN` 或显式指定 `--social-origin https://login.example.com` 的安装继续使用独立域名，回调保留 `https://login.example.com/{provider}/{projectId}/callback`。此模式须单独准备 DNS 和覆盖该域名的证书。集群部署见下节。

本地回归可运行 `python3 -B scripts/check-social-login.py --project-domain`。测试使用本机 GoTrue v2.200.0 和 supabase/postgres:17.6.1.136 镜像，验证六个渠道的配置和授权重定向，不跟随重定向到第三方平台。

| 渠道 | 输入 | 身份依据与限制 |
| --- | --- | --- |
| 抖音 | Client Key、Client Secret | 默认登记 `https://项目域名/oauth/v1/douyin/callback`，以 Manager 显示的完整地址为准。启用后以 `custom:douyin` 发起登录。 |
| TikTok | Client Key、Client Secret | Login Kit for Web，需要 `user.info.basic`。登录标识为 `custom:tiktok`。 |
| 微信 | 网站应用 AppID、AppSecret | 扫码，AppID + OpenID。无小程序或公众号支持 |
| 微博 | App Key、AppSecret | 网站应用，App Key + uid |
| 支付宝 | AppID、应用私钥、支付宝公钥或三个证书文件 | RSA2 2048 位，私钥支持 PKCS#1、PKCS#8，公钥使用 SPKI。需要 auth_user 和 open_id |
| 淘宝 | App Key、AppSecret | 需应用获准授权目标用户且返回 taobao_user_id。商家授权不足以证明消费者可用 |

首次启用后锁定应用 ID。密钥留空表示沿用，输入新值可轮换。保存时对 GoTrue 执行注册或更新并回读，遇到外部管理的同名配置会停止。若出现同步失败，重新加载并检查再保存。域名变化后需重新配置开放平台并重新保存。控制台的 Test saved login 发起真实授权并跳转到项目默认站点，请先检查 Site URL。保存成功不表示真实登录成功。

## 在创建向导中预配置

单机创建向导的第 3 步 Security & integrations 下，在 Auth 开启时展开 Social login 中需要的渠道。可以一次配置多个渠道。最后一步仅列出选中的渠道名称，关闭 Auth 会使本次创建请求省略全部第三方登录凭据。

项目和渠道草稿在同一数据库事务内创建。草稿独立加密存储，不进入普通项目配置或 Compose 文件。安装成功后，留在向导中的用户会进入首个所选渠道的设置页。若中途离开，可从项目的 Third-Party Auth 重新进入。逐个复制项目专属回调地址、登记到开放平台、启用并保存。只有启用时才向 GoTrue 注册。

## 支付宝证书模式

默认沿用公钥模式。切换 Certificate mode 后，填写应用私钥，上传或粘贴以下 PEM 文件，每项最多 32 KB。

- Application certificate 使用与应用私钥匹配的应用公钥证书。
- Alipay public certificate 使用支付宝平台 RSA2 公钥证书。
- Alipay root certificate bundle 使用开放平台提供的可信根证书包。若需要中间证书，在相应叶证书之后按 PEM 格式附加。

保存和换码时都检查证书链、有效期和应用密钥匹配关系。请求签名包含 app_cert_sn 和 alipay_root_cert_sn。响应中的 alipay_cert_sn 必须匹配已配置的平台证书，且 RSA2 验签通过。序列号规则参考[支付宝官方 SDK](https://github.com/alipay/alipay-sdk-php-all/blob/master/v2/aop/AopCertClient.php)。

更换平台证书时需手动更新，系统不会自动下载陌生证书或回退到公钥模式。留空沿用同一模式的现有材料。证书过期时，可以不更改凭据直接关闭渠道。当前仅以本地生成证书验证，发布前仍应使用获批应用逐项确认。

## 业务调用示例

### 头像和昵称

升级所有 `oauth-gateway` 副本后，已有用户需要用原渠道重新完成一次授权登录。刷新 Supabase 会话不会访问第三方平台。无需删除用户、重建渠道或迁移数据库。旧网关不能消费带资料的新版一次性凭据，混合版本期间未完成的登录可能需要重新发起。升级 Manager 和 Web 后，在 Authentication → Users 查看头像、显示名和渠道。

网关用平台换码结果确定原账号，再按各平台接口查询公开资料。GoTrue 的 [OAuth 资料字段](https://github.com/supabase/auth/blob/v2.199.0/internal/api/provider/provider.go) 包含 `nickname`、`name`、`full_name`、`avatar_url`、`picture`。平台仅返回其中一项时，只填写对应字段。平台令牌不写入资料、一次性凭据或应用日志。

| 渠道 | 资料来源和前提 |
| --- | --- |
| 抖音 | 网站应用在开放平台开通「获取用户基本信息」并获得 `user_info` 授权。网关调用[获取用户公开信息](https://developer.open-douyin.com/docs/resource/zh-CN/dop/develop/openapi/account-permission/get-account-open-info)，读取 `data.nickname` 和 `data.avatar`。 |
| TikTok | [User Info](https://developers.tiktok.com/docs/en/tiktok-api-v2-get-user-info) 的 `user.info.basic` 提供 `display_name` 和 `avatar_url`。 |
| 微信网站扫码 | 使用网站授权的 access token 请求 `/sns/userinfo`，读取 `nickname` 和 `headimgurl`。 |
| 微博 | 请求 [users/show](https://open.weibo.com/wiki/2/users/show)，核对 uid 后优先读取 `screen_name` 和 `avatar_large`。 |
| 支付宝 | 需要 `auth_user` 和[会员授权信息查询](https://developer.alibaba.com/docs/api.htm?apiId=1218&docType=4)权限。换码和资料响应分别验签，读取 `nick_name` 和 `avatar`。 |
| 淘宝 | 使用[换码返回的账号名](https://developer.alibaba.com/docs/doc.htm?articleId=102635&docType=1) `taobao_user_nick`，平台可能返回混淆值。[头像接口](https://developer.alibaba.com/docs/api.htm?apiId=26303)要求混淆 nick，普通账号名或权限不足时可能只有昵称。 |

使用控制台提供的登录模块，`const session = await login.complete()` 后即可读取 `session.user.user_metadata?.nickname` 和 `session.user.user_metadata?.avatar_url`。网关不会写入业务应用自建的 `public.profiles` 表。

同一账号关联多个平台时，用户级字段可能随最近一次登录更新。手动绑定成功时，资料可能只写入对应身份。需要特定渠道的资料时，使用当前用户的身份记录。

```js
const { data, error } = await login.client.auth.getUser()
if (error) throw error
const profile = data.user.identities?.find(i => i.provider === 'custom:douyin')?.identity_data
const nickname = profile?.nickname ?? profile?.name ?? profile?.full_name
const avatar = profile?.avatar_url ?? profile?.picture
```

昵称和图片只用于展示。账号关联与权限判定继续使用用户 ID。Users 页面仅自动加载已列入管理台名单的 HTTPS 图片域名，地址过期、域名未收录或加载失败时显示首字或默认图标。若 SDK 返回了地址但没有图片，检查该地址是否过期，避免记录带签名的完整地址。

如果 SDK 也没有资料，在网关日志查找 `social profile incomplete`。抖音返回 `permission_denied` 时检查应用能力及用户授权，`identity_mismatch` 表示账号或应用标识校验失败，`missing_fields` 表示部分字段缺失或不可用，`unavailable` 表示平台调用、解析或验签失败。资料查询最多等待 3 秒。失败时登录仍可继续，网关省略缺失字段，已有用户资料不会被空值覆盖。网关的 `/userinfo` 返回成功只能说明身份已交给 GoTrue。

### 渠道兼容范围

| 渠道 | SDK provider | 身份字段 | 已验证 | 待确认 |
| --- | --- | --- | --- | --- |
| 抖音 | `custom:douyin` | open_id | 真实账号授权、回调和资料展示，模拟测试覆盖 GoTrue v2.199.0 PKCE 和已有账号补齐资料 | — |
| TikTok | `custom:tiktok` | open_id | 模拟资料、GoTrue v2.199.0 PKCE | Login Kit 真实授权 |
| 微信网站扫码 | `custom:wechat` | openid | 模拟换码、GoTrue 登录及刷新、RLS | 网站应用审核、真实扫码 |
| 微博 | `custom:weibo` | uid | 大整数 uid、PKCE、刷新、RLS | 应用权限及真实回调 |
| 支付宝 | `custom:alipay` | open_id | 公钥模式 RSA2 签名及验签、PKCE、刷新、RLS、证书配置 | 网页授权及实际返回字段 |
| 淘宝 | `custom:taobao` | taobao_user_id | 字符串 ID、缺字段拒绝、PKCE、刷新、RLS | 消费者授权范围 |

### 在 Chrome 复验 SDK

在隔离的测试机准备 Docker、Chrome 和 scripts/social-lab/deps-aarch64.json 中锁定的 arm64 离线依赖，使用绝对路径 work 指向依赖缓存。

```sh
tools_dir=$(mktemp -d)
npm install --prefix "$tools_dir" --ignore-scripts --no-audit --no-fund \
  @supabase/supabase-js@2.120.0 @playwright/cli@0.1.26
export PLAYWRIGHT_CLI="$tools_dir/node_modules/.bin/playwright-cli"
sdk="$tools_dir/node_modules/@supabase/supabase-js/dist/umd/supabase.js"
for provider in wechat weibo alipay taobao douyin tiktok
do
  python3 -I -B scripts/social-lab/social.py --standard --provider "$provider" --browser-sdk "$sdk" "$work" || break
done
```

只传入可信的本地 SDK 包。演练使用独立临时浏览器会话和 127.0.0.1 随机端口。浏览器运行控制台使用的模块模板，生成 S256 挑战并跳转。回环服务将授权请求转交隔离网络内的真实 GoTrue 和网关，代替用户完成模拟平台确认，再将 GoTrue 的业务回调交还浏览器。浏览器执行 PKCE 换码，检查并发调用只发出一次换码请求，重载页面后恢复会话、刷新并核对原用户 ID。未访问真实开放平台，也未验证公网 HTTPS、生产反代或真实平台的交互界面。

### 浏览器端 PKCE 接入

在单机的 Third-Party Auth 选择渠道，展开 Connect ... to your web app，复制为 `social-login.mjs`。也可使用[微信模板](../../apps/web/src/features/authentication/social-login.mjs)，手动替换项目 API 地址和上表的 provider。草稿可以提前复制，实际登录前须完成回调登记、启用和同步。示例只接收项目 publishable 或 anon key，平台密钥及 service_role 不得打包到浏览器。

安装支持自定义渠道的 @supabase/supabase-js，在业务站点为 /auth/callback 配置页面路由和刷新回退。把完整业务地址（例如 https://app.example.com/auth/callback）加入 Supabase Redirect URLs。开放平台登记的是控制台显示的网关回调。登录页和业务回调页保持同源，使用同一浏览器存储。

```js
import { createClient } from '@supabase/supabase-js'
import { createSocialLogin } from './social-login.mjs'

const login = createSocialLogin(createClient, import.meta.env.VITE_SUPABASE_PUBLISHABLE_KEY)
const message = document.querySelector('#message')
if (location.pathname === '/auth/callback') {
  try {
    await login.complete()
    location.replace('/')
  } catch {
    message.textContent = '登录未完成，请返回登录页重试。'
  }
} else {
  document.querySelector('#sign-in').onclick = async () => {
    try {
      await login.start()
    } catch {
      message.textContent = '登录暂时不可用，请稍后再试。'
    }
  }
}
```

此例使用 Vite，页面提供 #message 和登录按钮 #sign-in。模块显式关闭自动换码。已初始化 SDK 的应用应复用同一套客户端配置，避免自动和手动换码同时运行。回调页会清理查询串和片段，失败后重新发起授权。请勿记录完整回调 URL。通过 `node --test scripts/test-social-login.mjs` 离线验证示例，测试使用模拟 SDK，不代表真实浏览器联调。

## 账号绑定与解绑

单机项目在 Authentication → Sign In / Providers 打开 Allow manual linking 并保存，等待 Auth 配置生效。此开关影响整个项目，默认不代为打开。

### 同一账号绑定验证

```sh
python3 -I -B scripts/social-lab/social.py --standard --multi "$work"
```

使用测试账号核对绑定、重复登录、账号冲突、解绑、旧会话与 RLS 隔离。

### 业务应用接入

从控制台选择对应渠道复制模块。应用只创建一个 Supabase 客户端，所有渠道共用它。已登录的应用可传入返回已有客户端的工厂，确保使用 PKCE 且关闭自动换码。每次操作只启动一个流程。

```js
const account = createSocialLogin(() => existingClient, publicKey)

// 仅在用户点击绑定后调用
await account.link()

// 跳转回来后，在 /auth/link/callback 处理
const session = await account.complete()

// 在用户另行确认解绑后，从当前用户的 identities 选择对应 identity_id
const updatedUser = await account.unlink(selectedIdentity.identity_id)
```

三段调用分别属于不同的用户操作。绑定需要已登录的非匿名账户。当前标签页保存发起人 ID、渠道和发起时间，10 分钟内回调时核对当前用户，完成换码后再确认身份。浏览器的检查用于防误操作，归属判定由 GoTrue 完成。切换账号或回调中断时先重新读取 getUser()，因为服务端可能已完成绑定。

| 返回码 | 应用处理 |
| --- | --- |
| already_linked | 当前账号已有关联，刷新列表 |
| identity_already_exists | 该身份已有归属，保持两个账户独立。禁止自动迁移、删除或按昵称合并 |
| account_changed、link_expired、link_unconfirmed | 核对当前账号和实际关联状态，必要时由本人重新发起 |
| identity_not_found、last_identity | 不发送解绑请求。检查所选 identity_id，并先验证另一个渠道能正常登录 |

解绑按当前用户、所选渠道和 identity_id 精确匹配。模块要求保留其他类型的身份，不能证明其他渠道当前可用。高风险业务应在操作前再次验证本人。已绑定身份的控制权不会由 Manager 管理员直接转移。

## 用户管理和审计

- 单机项目的 Authentication → Users 展示每页最多 100 个账号。可按当前页的显示名、UUID、邮箱、电话或渠道筛选，也可创建或邀请账号。GoTrue 列表未返回身份明细时，渠道取自 `app_metadata`，单个身份的最近登录时间留空。创建时自动确认邮箱默认关闭。无邮箱的第三方账号按 UUID 识别。
- 单机的 Third-Party Auth → Gateway activity 展示该项目、该渠道最近 100 条事件。回调成功率只统计其中的 callback，拒绝、重放和授权失败都会影响分母。token 和 userinfo 单独展示。绑定也会经过网关，网关无法判断下游会话是否签发。
- Manager 迁移 062 按项目和渠道最多保留 1000 条事件。网关通过私有 Unix 套接字发送固定阶段、结果和耗时，Manager 记录时间。无授权码、令牌、平台身份、请求参数或错误原文。投递超时按 250 毫秒处理，失败会告警并可能漏计，不中断用户授权。升级时先更新 Manager 再更新网关。
- 普通项目在 Authentication → Users → Social login activity 自动加载统计。升级 Manager、Provisioner 和远程项目所在节点后生效。接口 `GET /api/projects/{id}/auth/login-report` 使用已绑定项目的数据库，只执行内置只读查询，SQL 超时 5 秒。接口不接受自定义 SQL。查询失败时单独显示不可用，不影响用户列表。
- 图表按 UTC 显示包含当天的最近 7 或 30 个自然日。切换渠道查看登录次数及已记录的绑定、解绑。Daily breakdown 中的去重人数按单日单渠道计算，跨渠道或跨日期不可直接相加。审计缺失不等于没有登录。
- Users 面板的 GoTrue login audit 提供[近 30 天只读 SQL](../../apps/web/src/features/authentication/social-audit.sql)。使用有审计读取权限的数据库连接执行，不向前端或匿名角色授予审计表权限。按 UTC 日、渠道汇总带有明确 provider 的登录次数、去重用户、已记录绑定和解绑事件。没有渠道的日志不归入任何渠道。GoTrue 不一定为每次绑定单独记账，零条记录不能证明没有绑定。可用历史取决于项目审计保留策略。
- 标准版 `--browser-sdk` 演练会在临时环境开启手动绑定，验证当前邮箱用户绑定与解绑、已有归属的身份被拒绝及原账号仍可登录。仅访问模拟平台，不发真实邀请。离线执行 `node --test scripts/test-social-login.mjs` 可复查冲突、切换账号和最后身份保护。

## 监控与排障

控制台每 30 秒检查当前渠道，可以点击 Check again。Gateway connected 说明 Manager 能访问网关且网关能通过私有套接字联系 Manager。它不验证 DNS、证书或外部应用资质。网关离线时允许停用已有渠道，阻止新启用。使用自定义宿主机端口时请替换下方示例。

```sh
curl -fsS http://127.0.0.1:18081/health/live
curl -fsS http://127.0.0.1:18081/health/ready
docker compose --env-file deploy/.env -f deploy/docker-compose.yml -f deploy/docker-compose.social.yml logs --tail 50 oauth-gateway
```

正常时两个端点均返回 204。仅 ready 返回 503 时检查 Manager 和 social-ipc 卷。日志按渠道、处理阶段、HTTP 状态、结果和耗时记录，不写入授权码、用户标识或令牌。denied 表示用户拒绝，platform_exchange_failed 表示平台换码或验签失败，capacity 表示临时授权容量耗尽。Nginx 仅转发授权、回调、换码和身份接口。

## 验收和回退

- 逐个验证首次和重复登录、不同用户的 RLS 隔离、刷新、拒绝授权、关闭入口及已有登录回归。记录两个独立用户的测试结论，不记录授权码或令牌。
- 授权状态有效期 5 分钟，一次性授权码和用户信息令牌各 1 分钟。Manager 通过私有套接字提供共享存储，默认本地库 social-grants.db 或显式配置的独立 etcd 只保存键摘要和加密载荷，按项目、渠道、客户端、配置版本、地址和阶段隔离。消费后不能重放。请将该文件及 WAL 排除在备份恢复之外，避免恢复已消费凭据。两个网关共用 Manager 和宿主机，单网关故障可接续尚未消费的授权，Manager 或宿主机故障期间登录不可用。
- 停用登录时在控制台逐个关闭渠道并保存。单机版保留共用网关和项目站点，未启用的渠道返回 404。保留项目用户与加密凭据。已有 Supabase 会话不随停用撤销。
- 备份时要保留 Manager 数据库及对应主密钥，分别保管。单独恢复项目 Postgres 不会恢复 Manager 的登录配置。控制面隔离恢复已演练，异机生产接管仍待验证。

- Nginx 配置校验、重载或 Compose 启动失败时，安装器恢复先前的站点文件，不保存新的登录域名。Compose 可能已经更新部分容器，请检查容器状态并按需使用此前版本重建。

统一验收命令、存量升级顺序、灰度和回退见[第三方登录发布检查清单](social-login-release.md)。

### 管理器到项目 Auth 的内部连接

受管安装通过 `deploy/docker-compose.auth-admin.yml` 将宿主机的 `/var/lib/sbi-auth` 只读挂载到 Manager 的 `/run/sbi-auth`。Nginx 为每个项目创建 `{slug}-{apiPort}.sock`，仅转发 Auth 管理接口。目录由 root 持有，组 10001 仅可读取和遍历。项目 API 继续绑定宿主机回环地址。升级时同时更新代理和 Manager，并保留此 Compose 覆盖文件。远程节点仍使用节点通道。

若保存时提示 Authentication service is unavailable，检查代理服务、对应项目的套接字、Manager 挂载和项目 API 容器。不要将项目管理端口开放到公网。
