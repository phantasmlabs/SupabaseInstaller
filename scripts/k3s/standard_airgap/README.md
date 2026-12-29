# 标准部署包

适用于 Linux amd64、systemd、Python 3.9+。包内包含 Manager 及内嵌界面、K3s、应用镜像和标准安装脚本。运行时还需可用的私网、SSH、对象存储及项目证书。先确认发布渠道可信，核对独立获得的 SHA256。不能把包内校验清单当作身份认证。

在 A 上以 root 身份运行，使用新目录，保留已有安装。

```bash
sha256sum -c sbi-linux-amd64.tar.sha256
mkdir -m 0755 /opt/sbi
tar -xf sbi-linux-amd64.tar -C /opt/sbi
cd /opt/sbi
./install.sh --help
```

先准备仅 root 可读的 S3 文件目录，文件名为 GLOBAL_S3_ENDPOINT、GLOBAL_S3_BUCKET、REGION、AWS_ACCESS_KEY_ID 和 AWS_SECRET_ACCESS_KEY。每个文件只写一个值，不加换行，可另放私有 CA 文件 ca.crt。入口配置文件示例为 `{"api":"https://api.example.org","tlsDirectory":"/etc/sbi/shop/tls"}`，目录中提供 fullchain.pem 和 privkey.pem，私钥权限 0600。

```bash
args=(--project shop --namespace sbi-shop --project-origin https://shop.example.org
      --s3-files /etc/sbi/shop/s3 --entry-config /etc/sbi/shop/entry.json)
./install.sh --check "${args[@]}"
```

确认预检通过，再执行 `./install.sh "${args[@]}"`。Manager 默认只监听 127.0.0.1:18080，通过 SSH 转发访问。完成首次管理员设置，在 Project Overview 中选择 Set up Elastic HA，指定已有的混合节点与仲裁节点，核对各自主机指纹及计划再执行。也可保持单机。

如部署中断，先查看失败阶段和节点归属。保留数据库与安装记录，避免覆盖旧发行包或以清空目录方式重试。

新建 Mixed 主备在同步确认后自动启动应用容量控制器。可用 `systemctl status sbi-mixed-capacity@shop.service` 核查。2 GiB 混合节点上的 Auth、Storage 副本随资源余量调整，Realtime 只保留一个实例。既有项目如仍使用只允许初始主机的旧数据库访问规则，Realtime 保留在原主机，不能仅替换 Manager 前端来启用迁移。
