# 测试与正式部署

| 分支 | 地址 | Watchtower 跟踪标签 |
| --- | --- | --- |
| `dev` | `https://dev.lolicon.llc` | `:dev`，推送 `dev` 后自动发布 |
| `master` | `https://vps.lolicon.llc` | `:latest`，合并 `dev → master` 的 PR 后自动发布 |

GitHub Actions 只把镜像发到 GHCR。服务器上的 Watchtower 每 60 秒检查一次，只更新带有当前 Compose 项目标签的应用容器；数据库和代理入口不参与更新。流水线成功表示镜像已发布，容器更新结果在服务器上确认。

日常开发从 `dev` 切分支，PR 合回 `dev`。在 GitHub 为两个分支开启 PR 保护，要求通过 `CI` 的 Go、Nuxt、Python、Deployment config 检查。`dev → master` 使用 merge commit。正式热修也先合入 `dev`，再随发布 PR 合入 `master`。旧 workflow 会在这次改造合入 `master` 后被移除。

## GitHub 配置

- 镜像发布优先使用仓库已有的 `GHCR_TOKEN`（有对应包的写权限）。若移除该 Secret，流水线会改用 `GITHUB_TOKEN`，此时需要在现有 GHCR 包（包括新增的 `deals-browser` 包）的 **Manage Actions access** 中授予本仓库写权限。正式 `production` Environment 可限制为 `master`；如之前配置了 **Required reviewers**，移除该规则才能在合并后自动发布。不需要服务器 SSH Secrets 或 `DEPLOY_*` 变量。
- 若镜像为私有，在服务器上用负责运行 Compose 的账号登录 GHCR，使用仅有拉取权限的凭据，再将该账号的 Docker 配置挂载给 Watchtower（例如 `~/.docker/config.json:/config.json:ro`）。公开镜像可直接拉取。应用容器镜像为 `linux/amd64`，正式 Agent 二进制仍提供原有多架构资产。

## 测试服务器

需要 Linux、Docker Compose v2.24.4 或更高版本，以及支持 Docker API 1.44 的 Docker Engine。让 `dev.lolicon.llc` 的 DNS 指向测试服务器，通过 Caddy 提供 HTTPS。若加访问控制，确保测试探针和验收人员能访问 HTTPS。

将 `docker-compose.yml.server`、`docker-compose.yml.dev`、`Caddyfile.dev` 复制到测试服务器的部署目录。如果服务器已有 HTTPS 反向代理，可以加一份 Compose 覆盖文件：移除 `gateway` 的宿主机端口映射，将它改成 HTTP 入口，让现有代理通过共享 Docker 网络转发。运行下列 Compose 命令时，把该覆盖文件作为最后一个 `-f` 参数。

- 将 `dev.env.example` 复制为服务器上的 `.env`。填入独立的 QuestDB 和 RabbitMQ 凭据、Redis URL（`redis://:<测试密码>@redis:6379/0`）和测试 GitHub OAuth App 的 Client ID。测试 OAuth App 的 Homepage URL 与回调 URL 都填 `https://dev.lolicon.llc/`。
- 从根目录的 `config.json.example` 创建 `config.json`，填写同一个测试 OAuth App 的 `clientId` 和 `clientSecret`、独立的 `jwtSecret` 以及测试管理员的 `adminId`。将 `frontendUrl` 设为 `https://dev.lolicon.llc`，`mcpPort` 设为 `12346`。能够直接访问 GitHub 时将 `githubHttpsProxy` 留空；无测试 SSH 代理时将 `sshProxy` 留空。`rabbitMqUrl` 使用 `amqp://<测试用户>:<测试密码>@rabbitmq:5672/`，需要时对 URL 中的凭据做百分号编码。其余内部服务默认地址可沿用示例。
- 创建 `redis/redis.conf`（设置 `requirepass`，与 `config.json` 的 `redisPasswd` 及 `.env` 的 Redis URL 一致）和 `llm/apis.json`（未启用公共额度时可写 `[]`）。Apprise 通知只发到测试接收端。SQLite、QuestDB、Redis、RabbitMQ 和缓存从测试机自己的数据目录或卷启动。
- 首次 `dev` 镜像发布成功后，在部署目录启动服务。后续只需等待 Watchtower 拉取。

```sh
docker compose -f docker-compose.yml.server -f docker-compose.yml.dev up -d --pull always
docker compose -f docker-compose.yml.server -f docker-compose.yml.dev logs --tail 30 watchtower
```

验收时从服务器确认运行中的应用镜像 `org.opencontainers.image.revision` 标签等于计划合入 `master` 的 `dev` 提交 SHA，再访问首页和 `/api/report/data/list`。版本标签可用 `docker image inspect --format '{{ index .Config.Labels "org.opencontainers.image.revision" }}' <正在运行容器的镜像 ID>` 查看。

用测试 GitHub 账号登录、创建测试主机。下载相应 Actions 运行的 `published-images` artifact，把其中的 `images.env` 和 Agent 的 Compose 模板放到测试探针服务器。为 **测试主机** 设置下面的变量（使用实际 ID 与网卡），然后检查探针页面是否显示上报：

```sh
export INSPECTOR_SERVER_URL=https://dev.lolicon.llc
export INSPECTOR_HOST_ID=123 # 替换为测试站生成的主机 ID
export INSPECTOR_NETWORK_IFACE=eth0
docker compose --env-file images.env -f docker-compose.yml.agent up -d
```

Agent 独立采集三网回程：默认每 `5m` 做一次 ICMP 探测、每 `24h` 做一次路由追踪，可通过 `INSPECTOR_RETURN_PING_INTERVAL`（最小 `1m`）和 `INSPECTOR_ROUTE_INTERVAL` 调整；`INSPECTOR_ROUTE_TELECOM`、`INSPECTOR_ROUTE_UNICOM`、`INSPECTOR_ROUTE_MOBILE` 同时配置两种探测的目标 IP。现有 Docker 部署需用新版 Compose 重建 Agent 容器，让 `NET_RAW` 生效；systemd 安装可运行 `install_agent.sh update` 更新 Agent 并补装 `nexttrace`。

NextTrace 随 Agent 安装到 `/usr/local/libexec/inspector/nexttrace`，容器内使用 `/app/libexec/nexttrace`。Agent 仅按绝对路径调用；如需使用其他副本，可设置 `INSPECTOR_NEXTTRACE_PATH`。更新和卸载仅管理 Agent 的私有副本。

`images.env` 也提供 `EXPORTER_IMAGE`。测试由 exporter 发起的可用性 Ping 或工具页路由追踪时，可启动 exporter 并在它的 `config.json` 中设置可访问的测试 `rabbitMqUrl`。任务通过 RabbitMQ 下发，后端的 `exporterUrl` 留空即可。正式 `install_agent.sh` 继续指向正式域名和正式 GitHub Release。

## VPS 优惠

使用 Deep Agent 时先按[灰度配置](../docs/deals/spec.md#deep-agent-灰度配置)填写线上 Fetch 和 Playwright MCP 连接及来源 ID。部署时同步 `llm/deals-mcp.example.json`，保留 `llm/data` 持久目录。下文 `deals-browser` 仅供旧链路使用。

开发环境可从 [dev.env.example](dev.env.example) 复制配置；已有 `.env` 只需追加其中的「VPS 优惠」部分。填写 `DEALS_INTERNAL_TOKEN`、`DEALS_LLM_BASE_URL`、`DEALS_LLM_API_KEY` 和 `DEALS_LLM_MODEL`，再设 `DEALS_ENABLED=1`。新库没有采集来源。管理员在「个人中心 → 优惠管理 → 来源与采集状态」上传[示例清单](../docs/deals/sources.example.json)或自定义清单，SQLite 保存后立即生效。邮件、浏览器和通知均可选，详见 [Deals 部署配置](../docs/deals/spec.md#部署配置)。

同步新的 Compose 文件，先用[单源预览](../docs/deals/spec.md#验收)检查清单，再在测试服务器部署目录运行：

```sh
docker compose -f docker-compose.yml.server -f docker-compose.yml.dev up -d backend llm
```

动态页面和匿名验券由可选的 `deals-browser` 镜像提供，不需要复制源码。设置 `DEALS_BROWSER_URL=http://deals-browser:8080` 后改用下列命令；容器带 Watchtower 标签，后续随镜像更新：

```sh
docker compose -f docker-compose.yml.server -f docker-compose.yml.dev --profile deals-browser up -d deals-browser backend llm
```

需要固定浏览器版本时，把对应的 `DEALS_BROWSER_IMAGE` 与其它 `*_IMAGE` 一起通过 `--env-file` 传入。

## 正式切换和发布

1. **首次合并前**，保留生产现有的 Compose 项目名、Watchtower、代理路由、配置和数据挂载。将 `NUXT_PUBLIC_GITHUB_CLIENT_ID` 设置为生产 `config.json` 里的 `clientId`，重建前端容器以应用该变量。检查各服务实际跟踪的 `:latest` 镜像地址；本流程将 Souin 发布到 `ghcr.io/flben233/lolicon-vps/souin`。
2. 确认 `dev` 镜像发布成功，并在测试站验收该版本，再合并 `dev → master` 的 PR。流程根据 PR 的 `dev` 提交 SHA 自动查找已发布的镜像清单，校验合并结果与该提交的代码树一致，然后添加 `prod-<master SHA>` 和 `latest` 标签并发布正式 Agent Release。找不到成功构建、清单缺失或代码树不一致时，发布失败且不会更新正式标签。
3. 等正式 Watchtower 拉取后，检查站点、API、GitHub 登录和探针上报。Watchtower 更新以容器为单位，多个镜像标签也不是原子切换；验收前应确认各服务都已更新。单独部署的 exporter 和容器 Agent 可按当前正式方案更新。

## 恢复和回滚

需要回滚时，暂停该环境的 Watchtower，将上一版 `published-images` 中的 `SERVER_IMAGE`、`FRONTEND_IMAGE`、`LLM_IMAGE`、`SOUIN_IMAGE` 作为额外的 Compose `--env-file` 传入，然后仅重建这四个应用服务（`up -d --no-deps backend frontend llm souin`）。启用了浏览器服务的环境同时传入 `DEALS_BROWSER_IMAGE` 并重建 `deals-browser`。恢复自动更新前先修正 GHCR 通道标签，再按原 Compose 配置重建服务。如果迁移后的数据不兼容旧版本，先按数据库备份恢复。
