# 单节点第三方登录发布检查清单

记录提交号、镜像摘要、平台版本和回退负责人。仅使用隔离测试项目和合成账号，不记录授权码、密钥和个人资料。

- 运行 `bash scripts/test-social-installer.sh`，确认安装、拒绝旧集群配置和代理回退。
- 参考[登录手册](social-login.md)准备 arm64 离线缓存、Docker、Chrome、Playwright CLI 和 Supabase JS UMD。用绝对路径执行 `bash scripts/accept-social-login.sh "$work" "$sdk"`。可选设置 `SOCIAL_TEST_TAG` 检查本地预构建的网关和 Manager 镜像。
- 逐渠道核验授权、重复登录、头像、昵称、绑定冲突、解绑和 RLS 隔离。模拟渠道结果不能代替真实平台审批和回调验收。
- 上线前验证原配置和加密凭据可以恢复。先用测试账号灰度。异常时关闭对应渠道，保留原用户和身份记录，按原镜像及配置回退。
