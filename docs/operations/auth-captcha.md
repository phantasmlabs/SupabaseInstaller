# Supabase Auth CAPTCHA

在项目的 **Authentication → CAPTCHA** 中配置 Cloudflare Turnstile 或 hCaptcha。新项目默认关闭，旧项目升级时保持原状。该设置保护项目的 Supabase Auth 接口，管理器自身的登录不受影响。

## 配置与启用

1. 在验证码服务商处登记**实际展示组件的应用域名**。将公开的 Site key 用于前端，Secret key 仅填写在管理器的密钥输入框中。
2. 先保持关闭并保存，待操作完成。独立部署允许在未启用时保存密钥。管理器按项目加密保存，后续读取只返回配置标记。换服务商时需填写匹配的新密钥。
3. 使用页面上的 Integration guide 将组件放入表单。提交注册、密码登录、找回密码、重发邮件、Magic Link 和 OTP 请求时传入新令牌。SDK 使用 `options.captchaToken`，REST 使用请求体中的 `gotrue_meta_security.captcha_token`。每次尝试后重置组件，遇到 `captcha_failed` 时提示重新验证。
4. 独立部署可在 **Test saved keys** 中提交从应用组件取得、尚未使用的令牌。管理器使用已保存的密钥请求服务商验证接口，这会消耗令牌，不会发起用户登录。此测试不检查 Auth 容器的网络连通性。测试不要使用访问令牌、刷新令牌或密钥。
5. 确认所有客户端和自动化调用方均已适配，且 Auth 可访问服务商，再开启并确认应用。配置变更可重建 Auth。受管 K3s 使用 Kubernetes Secret 引用，需在启用时提交密钥，停用会移除密钥引用，不提供管理器代验令牌。
6. 使用实际应用比对缺少令牌的请求和有效令牌的请求。需要回退时关闭并保存。独立部署可选择继续保留或移除密钥。

## 配置接口

独立部署通过已有管理器会话和 CSRF 保护的 `PATCH /api/projects/{id}/configuration/captcha` 单独保存。示例使用占位符。

```json
{
  "value": {
    "enabled": false,
    "provider": "turnstile",
    "siteKey": "PUBLIC_SITE_KEY",
    "secret": { "action": "replace", "value": "PRIVATE_SECRET_KEY" }
  }
}
```

使用 `retain` 沿用已有密钥，使用 `remove` 删除已停用的密钥。服务端不信任客户端提供的 `secretSet`。测试接口为 `POST /api/projects/{id}/configuration/captcha/test`，请求包含已应用的 `revision` 和一次性 `token`。请勿记录请求体。

启用时 Auth 接收 `GOTRUE_SECURITY_CAPTCHA_ENABLED`、`GOTRUE_SECURITY_CAPTCHA_PROVIDER` 和 `GOTRUE_SECURITY_CAPTCHA_SECRET`。Site key 仅供应用集成使用。部署时需妥善保护 Auth 的运行环境文件及容器访问权限。

## 本地回归

使用已有的 GoTrue v2.200.0 和 Postgres 镜像运行以下命令。它们使用隔离的临时容器和测试值，检查缺令牌拦截、刷新与 PKCE 参数校验、X 及六种自定义 OAuth 授权跳转。有效真人令牌需另行验收。

```sh
python3 -B scripts/check-social-login.py --captcha turnstile
python3 -B scripts/check-social-login.py --captcha hcaptcha
```

参考 [Supabase CAPTCHA](https://supabase.com/docs/guides/auth/auth-captcha)、[Turnstile 组件](https://developers.cloudflare.com/turnstile/get-started/client-side-rendering/) 和 [hCaptcha 组件](https://docs.hcaptcha.com/configuration/)。
