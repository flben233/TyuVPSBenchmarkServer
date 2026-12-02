# 测试与正式部署

| 分支 | 地址 | 发布入口 |
| --- | --- | --- |
| `dev` | `https://dev.lolicon.llc` | 推送到 `dev` 后由 `Deploy` 自动部署 |
| `master` | `https://vps.lolicon.llc` | 验收后合并，手动运行 `Deploy` |

日常开发从 `dev` 切分支，PR 合回 `dev`。在 GitHub 为两个分支开启 PR 保护，要求通过 `CI` 的 Go、Nuxt、Python、Deployment config 检查。`dev → master` 使用 merge commit；正式热修后把 `master` 合回 `dev`。启用新流程前先部署下面的服务器模板，旧 workflow 会在这次改造合入 `master` 后被移除。

## GitHub 配置

1. 创建 `dev` 和 `production` 两个 Environment，分别只允许 `dev`、`master` 部署。正式环境可设置审批人。
2. 在每个 Environment 配置变量 `DEPLOY_HOST`、`DEPLOY_USER`、`DEPLOY_DIR`（绝对路径），非默认 SSH 端口另设 `DEPLOY_PORT`。配置独立的 Secret `SSH_PRIVATE_KEY`（部署私钥）和 `SSH_KNOWN_HOSTS`（经核实的服务器主机密钥条目）。部署用户需能运行 Docker。
3. 给仓库 Actions 授予 `ghcr.io/flben233/lolicon-vps/*` 现有包的写权限。如果镜像为私有，在各服务器上为部署用户单独配置仅能拉取镜像的 GHCR 凭据。应用容器镜像沿用 `linux/amd64`，正式 Agent 二进制仍提供原有多架构资产。

## 测试服务器

需要 Linux、Docker Compose v2.24.4 或更高版本、Bash、`curl`、`jq`、`flock`。让 `dev.lolicon.llc` 的 DNS 指向测试服务器，开放 TCP 80/443 给 Caddy。若加访问控制，确保测试探针和部署检查能访问 HTTPS。

将 `release.sh`、`docker-compose.yml.server`、`docker-compose.yml.dev`、`Caddyfile.dev` 复制到测试服务器的 `DEPLOY_DIR`。服务器上的模板和配置由运维维护；模板更新时先同步到服务器再部署，Actions 只传镜像清单。

- 将 `dev.env.example` 复制为服务器上的 `.env`。填入独立的 QuestDB 和 RabbitMQ 凭据、Redis URL（`redis://:<测试密码>@redis:6379/0`）和测试 GitHub OAuth App 的 Client ID。测试 OAuth App 的 Homepage URL 与回调 URL 都填 `https://dev.lolicon.llc/`。
- 从根目录的 `config.json.example` 创建 `config.json`，填写同一个测试 OAuth App 的 `clientId` 和 `clientSecret`、独立的 `jwtSecret` 以及测试管理员的 `adminId`。将 `frontendUrl` 设为 `https://dev.lolicon.llc`，`mcpPort` 设为 `12346`，`githubHttpsProxy`、`sshProxy`、`exporterUrl` 如无测试专用服务则留空。`rabbitMqUrl` 使用 `amqp://<测试用户>:<测试密码>@rabbitmq:5672/`，需要时对 URL 中的凭据做百分号编码。其余内部服务默认地址可沿用示例。
- 创建 `redis/redis.conf`（设置 `requirepass`，与 `config.json` 的 `redisPasswd` 及 `.env` 的 Redis URL 一致）和 `llm/apis.json`（未启用公共额度时可写 `[]`）。Apprise 通知只发到测试接收端。SQLite、QuestDB、Redis、RabbitMQ 和缓存从测试机自己的数据目录或卷启动。
- 在部署目录中执行 `docker compose -f docker-compose.yml.server -f docker-compose.yml.dev config --quiet` 校验配置。首次合入 `dev` 后检查 `Deploy` 运行结果；当部署通过，下载该次运行的 `deployed-images` artifact，里面是 `images.env`。

用测试 GitHub 账号登录、创建测试主机，再将 Agent 的 Compose 模板和该次运行的 `images.env` 放到测试探针服务器。为 **测试主机** 设置下面的变量（使用实际 ID 与网卡），然后检查探针页面是否显示上报：

```sh
export INSPECTOR_SERVER_URL=https://dev.lolicon.llc
export INSPECTOR_HOST_ID=123 # 替换为测试站生成的主机 ID
export INSPECTOR_NETWORK_IFACE=eth0
docker compose --env-file images.env -f docker-compose.yml.agent up -d
```

`images.env` 也提供 `EXPORTER_IMAGE`，测试 Looking Glass 时可在独立测试节点按需启动 exporter。正式 `install_agent.sh` 继续指向正式域名和正式 GitHub Release。

## 正式切换和发布

1. 保留生产原有的 Compose 项目名、服务名、代理路由、配置和数据挂载。在实际生产模板中合入 `docker-compose.yml.server` 的镜像变量和 OAuth 变量；`.env` 的 `NUXT_PUBLIC_GITHUB_CLIENT_ID` 使用生产 `config.json` 里的 `clientId`。将 `release.sh` 放到同一目录。不要用测试模板覆盖生产配置。
2. 停止当前项目和任何外部的 Watchtower 更新。模板中 Watchtower 的 profile 默认不启用。在正式部署目录运行 `bash release.sh record-current production`，从正在运行的容器记录当前的 registry digest。先确认这些镜像可按 digest 拉取并备份数据库。
3. 记录已验收的 `dev` Actions run ID（运行 URL 末尾的数字），合并 `dev → master`，在 GitHub Actions 手动运行 `Deploy`，分支选 `master`，填入 `dev_run_id`。流程校验测试运行成功且代码树一致，按 digest 部署测试通过的镜像。首页和报告 API 检查通过后，才更新 `prod-<master SHA>`、`latest` 和正式 Agent Release。
4. 正式站验收 GitHub 登录、关键功能和探针上报。单独部署的 exporter 和容器 Agent 可使用该次发布的 `prod-<master SHA>` 标签更新。

## 恢复和回滚

部署目录的 `.deploy-current.env` 和 `.deploy-previous.env` 保存最近两次成功启动的服务镜像。手工命令也要进入相应服务器的 `DEPLOY_DIR` 执行：

```sh
# 正式发布在部署检查阶段失败：恢复最后成功的一组镜像。
bash release.sh restore production

# 新版本部署成功后发现业务问题：回退到上一组镜像。
bash release.sh rollback production

# 在测试环境演练回滚。
bash release.sh rollback dev
```

测试部署失败时会尝试自动恢复到上一次成功状态。正式发布失败由运维判断是否可直接恢复镜像；如果迁移后的数据不兼容旧版本，先按数据库备份恢复。上述命令只切换当前服务器的应用镜像。若已更新 `latest`、外部探针或 exporter，需另行恢复这些渠道的版本。
