# 自动排空与本机恢复点采集

[capture-local-point.py](../../scripts/capture-local-point.py) 在 Linux 主机上依次停止登记的入口、后台写任务和 Storage API，将专用对象卷重挂为只读，通过 Manager HTTPS 接口创建启用元数据协调的[本机恢复点](local-recovery-points.md)。工具会等待任务完成，检查项目 ID、slug、配置修订、恢复点 ID 和表锁回执，恢复卷的读写权限后依次恢复 Storage API、后台任务和入口。正常运行也会中断业务，必须使用维护窗口。

## 适用条件

- 本机文件后端。项目下的 volumes/storage 须独占一个已挂载的 ext4 或 XFS 块设备文件系统，挂载点必须是文件系统根，不能有子挂载、链接或其他用途。安装后确认 Provisioner 已挂载同一存储。脚本检查 Linux mountinfo 上挂载点和文件系统本身均为只读，避免仅限制一个绑定挂载。普通项目目录、网络存储以及外部 S3 不适用。
- 由管理员提前把全部入口、后台任务和 Storage API 分为三组独立 systemd vendor 单元，均以 enabled、active 运行，支持 mask 和按顺序恢复。停止单元必须排空连接并阻止自动重启，不能只停止一个空包装进程。禁止登记 PostgreSQL、Manager、Provisioner、监控协调器或 Docker 守护进程。单独处理未完成的分段上传。维护期间禁止其他控制面重新启动容器或重挂卷。
- 备份仓库、密钥、可写状态目录和 PostgreSQL 数据都在该对象卷外。先确认 Manager 的本地备份与协调功能均可用。元数据表锁最多保持 5 分钟。较长的业务一致性停写需要额外规划。
- root 在管理端执行，脚本与受信的 ha-site.py 同目录。通过独立方式将专用 Manager 会话写入仅 root 可读写的 0600 JSON 文件，键名为 session 和 csrf，分别为 supabase_manager_session 的值和对应的 CSRF token。脚本仅向配置的受信 HTTPS 源发送凭据，不跟随跳转。维护完成后撤销会话。

## 操作

每次新建 root 持有、权限为 0700 的空状态目录。将下列配置以 0600 权限保存在受保护目录。项目目录和身份须与实际 project.json 匹配。

```json
{
  "manager": "https://manager.example.org",
  "projectId": "project-id",
  "project": "/opt/supabase-manager/projects/app",
  "state": "/srv/backup-control/run-01",
  "sessionFile": "/secure/manager-session.json",
  "units": {
    "ingress": ["supabase-app-ingress.service"],
    "jobs": ["supabase-app-jobs.service"],
    "storage": ["supabase-app-storage.service"]
  }
}
```

```sh
sudo /usr/bin/python3 -I -B scripts/capture-local-point.py --config /secure/capture.json --confirm project-id
```

结果为 SUCCEEDED 且退出码为 0 时，核对 Manager 中的 operationId。任务明确失败、取消或拒绝时脚本会恢复服务并返回非零。保留状态目录。使用同一配置重复调用不会重复提交已登记任务。

若中断，先核对 capture.json 和 Manager 的备份列表。以下操作均在原命令追加参数。

- draining、frozen 阶段可续跑，也可以使用 --cancel-before-submit 撤销停写。
- submitting 表示提交结果未知。先在 Manager 查明本窗口实际新建的协调恢复点，以 --adopt 加其 operationId 关联任务。该阶段禁止直接重复 POST 或重开写入。若没有找到任务，需在独立管理端排除在途请求、确认未采集后按现场维护流程恢复。不要关联无关恢复点。
- waiting、restoring 阶段重跑原命令。会话到期后替换同路径下的会话文件。故障时检查实际挂载、停止状态与配置版本，尤其在主机重启或服务状态不明后不能依据旧记录确认一致性。脚本不会将未验证的任务结果当作成功。
- 本地测试使用临时项目及模拟 Manager、挂载和 systemd，未操作主机服务或实际设备。

远端单机项目在所属 Agent 主机运行。配置中同时提供 `nodeId` 和 Manager 的逻辑 `slug`，`project` 指向 `NODE_PROJECT_ROOT/.node-<nodeId>/remote-<摘要>`。停写前校验节点目录、项目 ID 和物理名称，随后按逻辑名称核对 Manager 回执。
