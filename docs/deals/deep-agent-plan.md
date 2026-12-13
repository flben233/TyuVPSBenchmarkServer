# Deals：批量 Deep Agent 与远程 MCP 执行计划

2026-12-12 · 接续[活动与工作流计划](workflows-plan.md)。本次调整任务执行方式，沿用原有活动生命周期、商家管理、邮件认证、价格历史和 AFF 规则。

**实施进度**：异步队列、断点、受控 MCP 工具、来源 Skill、批量处理与管理页已接入。真实私有模型通过本地转接的官方 Fetch 包读取 RackNerd 线上专页，提取到 1 个活动、5 个套餐；DMIT 多跳使用本地样本。Microsoft Playwright MCP 本地实例已实测导航、快照、截图，并在隔离测试页验证试券、过期提示、登录即停和会话隔离。模拟模型等待 125 秒期间心跳持续推进，重启后从已读取 Skill 的断点恢复。两个 dev 托管端点已分别完成 RackNerd 线上读取。所有来源统一使用异步任务；真实匿名购物车、邮箱和长期成本仍待验收。部署及思考强度设置见[当前规格](spec.md#deep-agent-配置)。

## 1. 目标和分工

Go 每批提交一次任务，Python 用一个 Deep Agent 完成初筛、访问、核验和结构化提取。一次任务可以产生多次模型推理和 MCP 调用。Go 不再参与逐轮对话，也无需维持数分钟的 HTTP 请求。

```text
Go 调度器 ──提交批次──▶ llm/deals 持久任务队列 ──▶ Deep Agent
    │                         ▲                    ├── 当前来源 Skill
    │                         │                    ├── ModelScope Fetch MCP
    │                   状态、事件、结果             └── Microsoft Playwright MCP
    ├──短轮询、增量同步───────────┘
    ├──校验版本和证据 → SQLite 活动、报价、库存、用量
    └──管理员任务列表、时间线、取消与重试、Apprise
```

- **Go**：保留独立上新与复查周期、RSS/Telegram 增量发现、只读 IMAP 认证与脱敏、去重、组批、结果校验和发布。官网可直接按入口提交发现任务，无需先拆成多个套餐再逐一请求模型。
- **Python**：`llm/deals` 使用 `create_deep_agent`、Deals 私有模型、结构化输出、任务级上下文和持久断点。Agent 选择工具与访问顺序，框架管理多轮消息、摘要和长结果。只开放本任务需要的工具及虚拟文件；不开放宿主机、Shell、SSH 或额外子 Agent。
- **不新增自写 Fetch 客户端**。两个远程 MCP 均通过现有 `langchain-mcp-adapters` 提供给 Agent。WebSSH 的 `MCP_SERVER_URL`、模型、会话、额度独立。人工 AFF 草稿入口单独保留。

## 2. MCP 独立配置

默认使用 `deploy/llm/deals-mcp.example.json`；自定义 `deploy/llm/deals-mcp.json` 忽略提交，只读挂载到 llm 容器 `/app/deals-mcp.json`。用 `DEALS_MCP_CONFIG_PATH` 覆盖路径。Go、来源清单和提示词不携带端点与凭据。

```json
{
  "mcpServers": {
    "fetch": {
      "transport": "streamable_http",
      "url": "${DEALS_FETCH_MCP_URL}",
      "headers": {"Authorization": "Bearer ${DEALS_FETCH_MCP_TOKEN}"}
    },
    "playwright": {
      "transport": "streamable_http",
      "url": "${DEALS_PLAYWRIGHT_MCP_URL}",
      "headers": {"Authorization": "Bearer ${DEALS_PLAYWRIGHT_MCP_TOKEN}"}
    }
  }
}
```

这是拟定的文件格式。加载器支持直接写 URL、受限的环境变量占位符、可选请求头，以及 `streamable_http` 和 `sse`。只解析配置中明确允许的变量。对声明但未赋值的参数明确报错，不发送空令牌。切换配置后重建或重启 llm，新任务使用新版本。

| 工具 | dev 接入 | 自部署切换 |
|---|---|---|
| Fetch | [ModelScope `@modelcontextprotocol/fetch`](https://www.modelscope.cn/mcp/servers/@modelcontextprotocol/fetch) 的在线实例 | 改为自建的同协议实例或其 HTTP 网关 |
| 浏览器 | 在线部署的 [Microsoft Playwright MCP](https://github.com/microsoft/playwright-mcp) | 例如内网 `http://playwright:8931/mcp` |

**dev 使用两个线上端点**，不启动本地 MCP 容器。ModelScope 详情页不是调用地址；实际 URL、认证和传输类型取自实例连接信息。Playwright 同样使用实际托管实例，不假定微软提供固定公共地址。自部署只替换配置，不改 Go、Agent、Skill 或业务数据。

接入时分别执行 `initialize`、`tools/list` 和真实最小调用，记录工具名、版本、延迟与能力缺口。管理页区分未配置、鉴权失败、连接超时、工具缺失和正常状态。单个 MCP 故障仅影响依赖它的任务。

### 工具使用约束

`mcp_tools.py` 只负责连接、能力检查和工具选择。`evidence.py` 在适配器拦截器中校验访问范围，给每次有效读取分配 `evidence_id`，记录真实工具、地址、任务和时间。公开网页按条目逐跳检查可达性；匿名试券快照另记套餐、商品入口、隔离上下文、父快照和操作阶段，不能作为普通网页证据。原生 `browser_tabs` 必须支持 `new`、`url`、`isolatedContext`，快照还需确认实际隔离上下文。打开商品、加入、填券及应用动作发送前写 SQLite 占用，断点重放不得再次执行。详见[商品标识与匿名验券](spec.md#商品标识与匿名验券)。

- **原生工具直连**：每个任务通过 `load_mcp_tools` 直接接入允许的服务端工具，保留名称、描述和参数。模型按[上游工具协议](https://github.com/modelcontextprotocol/servers/tree/main/src/fetch)使用 `fetch`，优先取 Markdown，截断时按需续读。CSS 选择器是结构提示，不是 Fetch 参数。批内由模型复用已读取的页面，适配器拦截器记录实际返回的证据。
- **浏览器按需使用**：动态价格、地区切换、图像证据和匿名验券使用 Playwright。一次任务内复用显式 MCP 会话，确保导航、快照和点击落在同一个页面；不同任务及不同试券案例使用隔离上下文，结束或取消时关闭。验收桌面 UA、会话隔离、重定向和网络出口约束；托管 Fetch 无法满足 UA 要求的来源走已验证的浏览器路径。
- **约束由程序执行**：公开读取从输入沿实际 HTTPS 链接跨域最多四跳，恢复断点时重建可达范围，Go 逐条回放证据路径。已登记域名不再是发现前提；官方身份和匿名验券仍需独立授权。禁止任意脚本、文件和登录操作。仅对允许的商品、账期、地区和公开券码执行匿名试券，记录前后金额；遇到登录、无法限制提交行为或无法确认会话隔离时停止并返回未核验。绝不下单。托管端须独立限制网络出口及重定向。
- **图文与邮件**：保留已有的脱敏邮件和图片快照输入；公开页面海报可由 Playwright 截图。私有邮件原文、邮箱凭据、个人链接、Cookie 和购物车会话不发给远程 MCP。工具输出作为不可信证据，不可改变工作流、权限或配置。

## 3. 来源 Skill 与批量处理

继续通过后台导入/导出 `sources.json`，以 SQLite 为配置来源。将 `workflow` 扩展为可编写操作步骤的 Markdown；调整当前 2,000 字节限制并约束总文件大小。Python 按来源生成只读虚拟 `/skills/<safe-id>/SKILL.md`，只挂载当前任务的 Skill。通用规则放系统提示词，Skill 写入口、判断线索、下钻步骤、证据要求、例外和停止条件。短工作流仍可用。

| 任务 | 分组方式与首版批量 | 典型操作 |
|---|---|---|
| `discover` | 同一官网或新闻入口一批 | DMIT 公告 → 活动 → 套餐；RackNerd 一页返回多个报价 |
| `extract` | 同来源、同 Skill 版本；论坛和 TG 最多 10 条，邮件同商家最多 5 封 | 批内筛选、按需跟进，合并同一期活动并逐项标记处理结果 |
| `review` | 同商家、同工作流和权限集合，最多 10 个活动 | 共享本轮页面，按活动和套餐 ID 核对价格、券码、库存 |

以上是初始上限。按文本、图片、上下文窗口及预算提前拆批。没有增量的订阅不创建提取任务。官网发现与既有活动复查独立，入口没有变化也允许复查下游库存。任务携带 `as_of`、原始 `published_at`、来源版本及候选哈希或活动 `revision`。同一活动在途时合并重复调度。

## 4. 异步任务协议与恢复

沿用内部 Bearer 认证。首版采用短请求和增量轮询；Python 使用独立持久卷保存轻量任务表、事件与 LangGraph 断点，不直接写 Go 业务库。由 FastAPI 生命周期内的有界 worker 消费，启动时恢复未完成任务。首版无需新增消息中间件。

| 内部接口 | 行为 |
|---|---|
| `POST /internal/deals/tasks` | Go 生成 `task_id`，附类型、来源快照、条目和预算。持久接收后返回 `202`；相同 ID、相同输入返回原任务，不同输入返回冲突 |
| `GET /internal/deals/tasks/{id}?after_seq=N` | 立即返回状态、心跳、累计用量、游标后的有限事件及下一游标 |
| `GET /internal/deals/tasks/{id}/result` | 读取可重复获取的终态结果，包括部分成功项、证据和失败原因 |
| `POST /internal/deals/tasks/{id}/cancel` | 幂等请求取消，停止后续推理和工具调用，释放会话 |

状态：`queued → running → succeeded / partial / failed / timed_out`；取消走 `cancelling → cancelled`。Go 另记结果是否已落库，区分「执行成功」与「已发布」。

1. Go 先在 SQLite 记录任务和条目占用，再提交。网络超时用原 ID 对账，不能产生重复模型任务。短轮询独立于分钟调度，不跨网络等待持有 SQLite 事务或配置读锁。
2. Python 用任务 ID 隔离上下文，持久化步骤和工具证据。重启后从有效断点继续；失效的浏览器会话重新建立，只重读必要页面，不盲目重放交互。明确失败后人工重试生成关联原任务的新 ID。
3. 结果每项包含 `item_id`、处理状态、活动或复查结论、证据 ID、简短理由。程序关联真实 URL、访问路径、时间、引用和图片编号。漏答、重复 ID、证据不符的条目独立重试，正常项先提交。`skipped` 只表示明确无关，工具错误不等同于无优惠或已过期。
4. Go 按条目版本和任务 ID 幂等落库；提交时重新检查来源、商家、候选哈希、活动版本及人工操作。配置切换时取消受影响任务，晚到结果不得覆盖人工下架。Go 重启后继续查询未落库任务。模型用量按任务累计值差额入账，包含失败和取消前已发生的调用。

## 5. 可观测性：先做时间线，再接真实 Agent

目标：管理员能判断**正在处理什么、在哪一步等待、等待了多久、已花费多少、失败后哪些条目需要重试**。

### 事件与心跳

从 DeepAgents/LangGraph 的运行事件和 MCP 调用包装层记录实际动作，不依赖模型生成进度。`task_id + seq` 唯一，Go 可断线续读。每条事件携带时间、阶段、条目 ID（如适用）、工具名或模型名、脱敏目标、耗时、调用结果、用量和错误分类。

```text
14:00:00  queued          dmit-news · discover · Skill 8c41d032
14:00:02  started         worker 已领取
14:00:03  tool_started    fetch · dmit.news
14:00:05  tool_finished   2.1s · 返回正文，仍有下一段
14:00:06  model_started   第 1 次推理
14:00:36  heartbeat       等待模型 30s · 上次有效进展 14:00:06
14:00:47  model_finished  41s · 输入/输出 token
14:00:48  tool_started    playwright · 读取商品页
14:02:13  succeeded       1 个活动、5 个套餐
14:02:15  applied         Go 已提交活动与证据
```

时间线仅为示例。独立异步心跳默认 10 秒，记录 `heartbeat_at` 和 `last_progress_at`，心跳不刷新有效进展时间。初始建议：连续 45 秒无心跳标记失联并对账；120 秒无进展提示等待过久；单次模型、MCP、全任务分别设超时，任务默认 10 分钟。另设排队期限、并发数、工具调用上限、单任务和每日 token 预算。按实测调整。失联时先查原任务，不直接新建副本。

### 管理后台与告警

- 在「优惠管理」增加任务列表：来源、任务类型、触发方式、状态、当前步骤、已完成条目/总数、排队和执行时长、最近心跳、模型及 MCP 调用数、token、失败原因。无法确定总量时显示阶段，不伪造百分比。
- 详情抽屉增量展示时间线、来源版本、逐项结果、证据、重试关系和最终入库状态。支持取消、只重试失败项。页面打开且有运行任务时每 3 秒刷新，后台对账不依赖页面是否打开。
- Go 提供受管理员鉴权保护的查询和操作接口，记录操作审计并生成 Swagger。Go、Python 结构化日志使用相同任务 ID。Apprise 覆盖持续失联、队列积压、MCP 故障和预算耗尽，复用冷却与恢复通知。
- 不记录模型内部推理、完整提示词、原始邮件、密钥、完整工具参数或截图正文。日志与时间线仅保留脱敏摘要；任务输入、断点和结果设清理期限，未确认落库的结果不提前回收，业务证据与价格历史独立保留。

## 6. 实施顺序与验收

| 顺序 | 改动 | 验收 |
|---|---|---|
| 1. 依赖和 MCP | 更新 `llm/requirements.txt`，补齐 `--no-deps` 构建所需依赖；新增配置加载、只读挂载和两套线上连接探测 | `pip check`、WebSSH 回归通过；真实 Fetch 分段、Playwright 导航、截图和隔离通过。模型兼容性按已确认处理 |
| 2. 长任务与观测 | 实现任务协议、持久队列、事件、心跳、取消、对账和管理页 | 用可控的分钟级模拟任务验证慢调用、断线续读、失联、重启、取消、超时及重复提交 |
| 3. Agent 与 Skills | 新增 `llm/deals/agent.py`、工作流加载和 MCP 工具约束，复用 `schemas.py`；升级单源预览 | DMIT 自主多跳，RackNerd 整页批量提取；工具调用可追溯，离线回放不访问外网 |
| 4. 批量提取与复查 | Go 组批、异步提交、按项校验和落库；完善 11 个公开源 Skill 和邮件模板 | LET 首帖时间、TG 海报、邮件脱敏、批次漏答、共享页面、售罄恢复、匿名试券及登录即停通过 |
| 5. 线上 MCP | 通过独立预览检查真实来源 | 统计每源活动、漏报、误报、模型调用、token、工具请求和耗时，核对各套餐的直链和价格 |
| 6. 统一任务入口 | 发现、提取与复查全部通过异步 Agent；后台设置任务推理强度 | 历史对照任务不发布，重启不重投已确认结果；新任务和重试使用所选档位 |

Go 回归放在 `test/`，Python 放在 `llm/tests/deals/`。上线前另测真实管理员权限、桌面与移动端时间线、生产构建、Compose 配置和通知。dev 实联需要两个实际 MCP 连接地址及其认证信息，通过部署配置提供。
