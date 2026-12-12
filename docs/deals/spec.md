# VPS 优惠采集与展示规格

## 目标

在 Lolicon VPS 的公开页面 `/deals` 定期发布 VPS 优惠活动，覆盖商家一手发布和网友二手分享，让用户看清**实付金额、付款周期、续费条件、信息来源和核验状态**。对 AFF 白名单内的商家，在能够直达对应套餐时使用站主的推广链接。完整目标和验收场景见[实施计划](workflows-plan.md)。

## 采集来源

| 来源 | 采集方式 | 来源标记 |
|---|---|---|
| NodeSeek、LowEndTalk（LET） | 从相关版块和 RSS 发现帖子，读取首帖；LET 按最后回复排序，采集以首帖发布时间和正文变化判断新增与编辑 | 已确认属于商家的账号标「商家发布」，其余标「网友分享」 |
| 固定数十家商家官网 | 为每家配置活动页、公告页或特价商品页；检查价格、库存和活动正文的变化 | 「官网」 |
| 商家官方 Telegram | 登记经官网链接或人工确认的公开公告频道；按消息 ID 增量读取，保留单条消息链接 | 「官方 Telegram」 |
| 商家邮件 | 现有邮箱 IMAP over TLS 只读拉取，按发件地址与可信收件服务的 DMARC 结果筛选 | 官方邮件，展示脱敏摘录 |

公开来源请求统一使用桌面 Chrome 的 User-Agent。论坛和 Telegram 按来源窗口增量采集，官网默认跟随上新周期。各来源独立记录进度和失败。商家可由清单或后台人工加入；网友分享中识别的未知商家可按原文域名登记，最后一个活动及库存追踪结束后清理。后台转人工后保留。

## LLM 模块拆包与配置

Deals 接入前，先把现有扁平的 `llm/` 按业务拆包，通过 WebSSH 回归后再新增 Deals：

- `llm/main.py`：保留 FastAPI 应用入口，负责挂载各自的路由；Docker 继续使用 `uvicorn main:app`。
- `llm/webssh/`：归拢现有 WebSSH 路由、会话、工作流、MCP 工具及模型配置。保留 `/new`、`/chat`、`/stop`、`/close` 的接口和 SSE 契约，也保留用户提供的 `llmApi` 和免费 API 池。拆包后，`APIS_CONFIG_PATH=apis.json` 仍从应用根目录读取，兼容现有 `/app/apis.json` 挂载。
- `llm/deals/`：提供仅供 Go 调用的内网提取入口，独立维护优惠提取工作流、模型客户端和配置。

Deals 使用站主配置的私有 OpenAI 兼容 API，通过部署环境注入 `DEALS_LLM_BASE_URL`、`DEALS_LLM_API_KEY` 和 `DEALS_LLM_MODEL`。这些配置由服务端管理，与 WebSSH 的用户配置、免费 API 池和额度分开。私有 API 未配置或暂时不可用时，Go 保留待提取的候选以便重试；WebSSH 可独立启动和使用。

## Agent、核验与发布

Go 复用 `internal/common/cron.go` 每分钟检查到期任务。SQLite 持久化候选哈希、上新截止时间、活动、套餐、价格、证据和下次复查时间。每次上新最多取 12 个候选，复查最多取 24 个到期活动。未切换的来源保留 `/screen`、`/extract`、`/review`。Deep Agent 来源通过 `POST /internal/deals/tasks` 持久化接收整批任务，Go 每 3 秒同步增量事件，终态后获取结果、校验条目版本和证据，事务提交成功再确认回收。人工下架优先于尚未返回的复查结果。

提取请求携带本次核验时间和可取得的首帖发布时间。Agent 用首发时间或首帖中明确注明的更新日期解释「今天」「明天」等相对日期，再用核验时间判断活动是否过期。仅有新回复的旧帖不重新提取；缺少日期依据时不补造截止时间。

每个套餐记录商家、套餐标识、机房、配置、**实付金额和周期**、续费价、优惠码、适用条件、截止时间、购买链接和来源证据。原文没写的字段留空；首购价和续费价分别记录。

- **来源与核验状态独立。** 官方页面能核对价格和付款条件时，标「已核验」并显示核验时间。只有网友帖子、但套餐、价格和付款周期明确且有原文链接时，也可以公开为「网友分享 · 未核验」。
- **同一活动合并。** 以商家、活动名、期次和券码归并。套餐、机房和账期是活动下的价格明细，通用券或全场折扣无需固定单价。
- **可用性按证据更新。** 部分售罄保留活动，全部售罄隐藏并继续检查库存。未核验达到隐藏阈值时暂时隐藏；超过 30 天、明确活动结束、优惠码失效或人工下架即停止追踪。普通调价不重置活动期次。

## AFF 链接

AFF 是商家清单上的独立白名单配置，记录官方购买域名、站主的推广标识、商家支持的链接格式和真实样例。

Agent 负责识别购买链接，并参考商家后台示例为新格式提出转换规则。**Go 只应用已验证的规则**，支持追加或替换推广参数、生成带目标地址的推广链接。转换后必须保留原套餐、机房、付款周期和优惠码。无法确认推广链接能直达对应套餐时，购买按钮使用原商品直链。

数据库保存原购买链接和来源证据；对外返回列表时生成推广链接。更新 AFF 配置即可应用到历史优惠，无需重新采集。前端在对应按钮旁标注「推广链接」，并提供独立的原文链接。

## 前端

在现有导航「搜索」旁增加「VPS 优惠」。Nuxt `/deals` 使用 Go 的 `GET /api/deals` 分页接口，支持 `q`、`region`、`billing_months`、`source`、`page` 和 `page_size`，视觉沿用站内现有样式：

- 参考 Looking Glass：28px 细字标题、16px 留白、无阴影 `el-card`、现有青绿色主题。
- 参考高级搜索：复用 Element Plus 控件和 `reactive-pagination.vue`，支持按关键词、机房、付款周期和来源筛选。
- 卡片优先显示套餐和实付价，例如 `$12.99 / 年`，下面展示配置、续费条件、来源标签及核验时间。手机端筛选项换行、卡片单列，加载和空状态沿用站内样式。

## 部署配置

在部署目录的 `.env` 中设置 `DEALS_ENABLED=1`，并为 LLM 容器提供 `DEALS_LLM_BASE_URL`（OpenAI 兼容地址，通常以 `/v1` 结尾）、`DEALS_LLM_API_KEY` 和 `DEALS_LLM_MODEL`。为 Go 和 LLM 配置同一个专用 `DEALS_INTERNAL_TOKEN`；Compose 默认通过 `http://llm:18000` 访问提取入口。重建 `backend` 和 `llm` 容器以应用环境变量。

新库没有采集来源。管理员在「个人中心 → 优惠管理 → 来源与采集状态」上传[示例清单](sources.example.json)或自定义文件。生产服务仅从 SQLite 恢复配置。`DEALS_ENABLED=0` 时可先导入和停用指定来源，定时任务在开关开启后运行。

| 后端变量 | 默认 | 用途 |
| --- | --- | --- |
| `DEALS_UPDATE_INTERVAL` | `30m` | 增量上新 |
| `DEALS_RECHECK_INTERVAL` | `6h` | 复查活动与库存 |
| `DEALS_HIDE_AFTER` | `168h` | 暂时隐藏阈值，小于 `720h` |
| `DEALS_DAILY_TOKENS` | `0` | 每 UTC 日按模型返回的 usage 计量；0 不限制 |
| `DEALS_NOTIFY_URL` | 空 | Apprise 接收地址，配合 `config.json` 的 `appriseUrl` |

三个时长使用 Go 时长格式，最小 `1m`。个人中心管理员「优惠管理」Tab 可查看活动、证据和价格，管理商家与来源，触发采集和复查；管理接口为 `GET/POST /api/admin/deals`。

### 来源配置与导入

`GET /api/admin/deals/sources` 下载当前人工配置，`POST /api/admin/deals/sources` 上传整份 JSON（管理员 Bearer 认证，`multipart/form-data` 的 `file`，最大 1 MiB）。导出不包含独立注册的商家、开关、用量和凭据。顶层必须同时有 `merchants`、`sources` 两个数组。未知字段、重复 ID、域名冲突、无效选择器或不匹配的 AFF 样例会拒绝导入，保留原配置。

导入是**全量替换**。成功后无需重启，旧任务中断，新任务使用新配置。未列出的源停止采集；删除来源或改变其工作流、选择器等采集规则会清除该源的候选、断点和游标。只改名称或间隔不清空候选。保留同 ID 的启停开关、累计用量、活动、证据和价格历史。上传 `{"merchants":[],"sources":[]}` 可清空人工配置。商家注册表独立保留；只在后台新增商家不会自动采集其官网。

- `merchants`：`id`、`name`、`hosts` 必填，首个域名是注册表中的官网，保持 ID 和该域名稳定。可配置 `aliases`、`forum_accounts` 和经确认的 `affiliate`。
- `sources`：`id`、`name`、`kind` 必填；非邮件使用公开 HTTPS `url`。`merchant` 引用本清单的商家 ID；`hosts` 为额外允许访问的域名。`forum` 用于跨订阅按主题去重，`categories` 过滤 RSS 分类。
- `campaign_name`：可选，仅用于明确属于单个活动的商家 `page` 专页。论坛、Telegram 等引用同一官网 URL 作为证据时共用该名称，期次和券码仍独立。承载多个活动的入口请留空。
- `interval` 控制轮询频率，至少 `1m`；未设置时官网页及商家 RSS 跟随上新周期，其余默认 `5m`。`workflow` 是来源的 Markdown 操作步骤（上限 16,000 字节），按任务生成独立虚拟 `SKILL.md`。`max_fetch` 是跟进页面预算（默认 4，最大 4）。`image_hosts` 可添加图片域名，海报识别需图文模型。`browser` 和 `views` 见下文。

| `kind` | `item_selector` | `content_selector` |
|---|---|---|
| `page` | 在商品区内逐卡拆分，留空时整区为一个候选 | 商品区，例如 RackNerd 的 `#plans` |
| `forum` | 主题链接 | 首帖正文 |
| `rss` | 订阅按 XML 条目解析；只有额外配置 `index_url` 才填写索引页公告链接选择器 | 跟进文章或首帖的正文 |
| `telegram` | 含 `data-post` 的消息容器 | 单条消息内的正文和海报 |
| `email` | 不使用 CSS，按 `senders` 匹配 | 由 MIME 解析 |

示例含 6 家商家、11 个公开来源。GreenCloud 的选择器只通过离线样本验证，实站曾返回 403。`views`、邮箱发件规则和 AFF 应按实际站点或账号配置。

### 可选：收信

在部署环境配置 `DEALS_IMAP_ADDR`（如 `imap.example.org:993`）、`DEALS_IMAP_USER`、`DEALS_IMAP_PASSWORD`（应用密码）、`DEALS_IMAP_FOLDER`（默认 `INBOX`）和 `DEALS_IMAP_AUTHSERV`（收件服务生成的第一条 `Authentication-Results` 中分号前的认证服务器 ID）。收件服务应覆盖伪造的同名认证头。在自定义清单的 `sources` 数组追加以下形式的来源，替换为确切的订阅发件地址：

```json
{"id":"vendor-newsletter","name":"商家订阅","kind":"email","merchant":"racknerd","senders":["newsletter@example.org"],"interval":"5m","workflow":"1. 只接受明确群发、公开且可重复使用的 VPS 促销，排除个人及一次性券。\n2. 核对原文、海报和截止日期，标记 public_promotion，证据使用原始 email: 编号。\n3. 不访问个性化链接，无法判断公开性时跳过。"}
```

首次回看 7 天；按邮箱、目录、UIDVALIDITY 和 UID 断点续收。使用只读模式与 BODY.PEEK，不更改已读状态。信件在本地解析，模型接收筛选后的内容和图片；建议指定仅存放商家营销邮件的目录。发件认证不通过或无法识别的邮件跳过。邮件来源不提供邮箱原文链接。

网关等待非流式响应超时时，可在部署 `.env` 设置 `DEALS_LLM_STREAM=1` 并重建 `llm`。仅改变 Deals 与模型之间的通信方式，需网关支持 OpenAI SSE 和 `stream_options.include_usage`；默认关闭。同步接口仍在收到完整结果并校验后才返回 JSON。

- 如果流式首包很快，但模型长时间推理，可设置 `DEALS_LLM_REASONING_EFFORT=low`。同步接口和 Deep Agent 均使用该参数；留空时不传 `reasoning_effort`，由模型决定。同步流式请求仍有 100 秒总时限。
- 对不支持图片的模型，可开启 `DEALS_EXTRACT_TEXT_ONLY=1`。仅同步 `/extract` 忽略配图，拒绝引用未发送的图片。带图邮件和带图且正文不足 20 个字符的文档仍需视觉模型，会保留待重试。原图快照仍在，纯文字提取可能遗漏仅在海报中标出的优惠。默认关闭。修改以上配置后重建 `llm`。

### Deep Agent 灰度配置

1. 保持 `DEALS_LLM_BASE_URL`、`DEALS_LLM_API_KEY`、`DEALS_LLM_MODEL` 使用同一私有模型。Compose 读取部署目录 `.env`，`DEALS_INTERNAL_TOKEN` 供 Go 和 Python 内网通信。
2. 在 `.env` 填写 `DEALS_FETCH_MCP_URL`、`DEALS_FETCH_MCP_TOKEN`、`DEALS_PLAYWRIGHT_MCP_URL`、`DEALS_PLAYWRIGHT_MCP_TOKEN`。使用 [ModelScope Fetch](https://www.modelscope.cn/mcp/servers/@modelcontextprotocol/fetch) 和 [Microsoft Playwright MCP](https://github.com/microsoft/playwright-mcp) **实例的连接地址**，不是详情页。默认读取 [独立配置模板](../../deploy/llm/deals-mcp.example.json)。若实例使用 SSE、不同认证头、无需令牌或自部署，复制为 `deploy/llm/deals-mcp.json`，设 `DEALS_MCP_FILE=./llm/deals-mcp.json`，修改 `transport`、`url`、`headers`；无认证时删除对应 `headers`。未填占位符的工具视作未配置。
3. `DEALS_SHADOW_SOURCES=racknerd-sale,dmit-news` 只记录新流程结果，旧流程发布。通过后把已验收的 ID 移到 `DEALS_AGENT_SOURCES`，此时由 Agent 接管。两个列表默认空，`*` 匹配所有来源，接管优先。清空并重建容器即可回退。两套流程都计入模型用量。
4. 在部署目录执行 `docker compose -f docker-compose.yml.server -f docker-compose.yml.dev up -d llm backend`。dev 连接线上 MCP，无需额外启动浏览器容器。进入「优惠管理 → Agent 任务与执行时间线 → 检查 MCP」检查认证和工具列表，再用单源预览验收实际页面。
5. Python 使用单进程、单执行器，`./llm/data` 挂载到 `/app/data`，保存任务、事件、证据与 LangGraph SQLite 断点。不要启动多个 worker 共享该目录。入队上限 64，排队超过 30 分钟不执行；单次 MCP 最多 45 秒，模型请求超时 150 秒。`DEALS_AGENT_TIMEOUT=600` 为整任务秒数，`DEALS_AGENT_TOKENS=120000` 为任务推理前检查的 token 上限。正在执行的调用可能超出阈值。后台区分 10 秒心跳、45 秒失联和 120 秒无进展，支持取消及仅重试未通过的条目。

Agent 在 `page` 源直接读取整个入口，可按需用 `item_selector` 提取卡片。订阅及邮件保留增量发现，每批最多 10 条、邮件最多 5 封，按图片和字节限制拆分。复查按商家及来源组批。浏览器仅对 `browser: true` 开放，使用隔离的 Playwright 会话，不暴露脚本和任意点击。托管端应使用桌面 UA、独立会话及受限网络出口；若 Fetch 无法设置 UA，可在 MCP 配置顶层加入 `browser_only_hosts` 域名数组，限定这些站点只走浏览器。`cart_hosts` 默认空，仅在验证隔离与表单行为后加入允许匿名验券的商家域名。遇到登录、未知账期、付款按钮或模糊表单停止；不下单。

管理接口 `GET /api/admin/deals/tasks` 返回最近 100 条任务；`GET /api/admin/deals/mcp-health` 探测 MCP；`POST /api/admin/deals` 可用 `{"action":"cancel","key":"任务 ID"}` 或 `retry`。只向管理员提供脱敏时间线，不返回原始模型输入和断点。

### 旧流程可选浏览器

设置 `DEALS_BROWSER_URL=http://deals-browser:8080`，并让浏览器和 LLM 共用同一个 `DEALS_INTERNAL_TOKEN`。执行 `docker compose -f docker-compose.yml.server --profile deals-browser up -d deals-browser backend`，测试站同时传入开发覆盖文件。浏览器使用独立发布的 `deals-browser` 镜像，带 Watchtower 标签；离线环境可用仓库内 Dockerfile 自行构建，或通过 `DEALS_BROWSER_IMAGE` 固定版本。来源 `browser: true` 开放默认渲染；`views` 可映射其他视图名到站点的只读切换选择器，如 `{"annual":"button[data-cycle=annual]"}`。

匿名验券首版支持有 `pid` 的 WHMCS `cart.php` 直链和可直接提交的优惠码表单。仅用临时会话，遇到登录、配置向导或不支持的表单保留未核验。未启动浏览器时仍可使用普通 Fetch。

补充商家 AFF 时，可用真实的商品直链和对应推广链接请求内网 `POST /internal/deals/affiliate-rule`（字段 `example_product`、`example_result`，用 `DEALS_INTERNAL_TOKEN` 作 Bearer 认证）。核对草稿确实直达同一套餐后，将返回的 `rule` 填入对应商家的 `affiliate`。Go 启用清单时会校验转换后的链接能复现确认样例。

## 验收

单源预览使用内存 SQLite，默认只采集。`-extract` 使用环境变量 `DEALS_LLM_URL` 和 `DEALS_INTERNAL_TOKEN` 调用内网服务。`-fixtures` 将网页访问限定在给出的 URL→正文样本中，禁用浏览器；模型调用仍需内网服务。

```sh
go run ./cmd/deals-preview -config docs/deals/sources.example.json -source racknerd-sale
go run ./cmd/deals-preview -config docs/deals/sources.example.json -source racknerd-sale -agent
go run ./cmd/deals-preview -config docs/deals/sources.example.json -source greencloud-sale -fixtures docs/deals/fixtures/sources.json
go run ./cmd/deals-preview -config docs/deals/sources.example.json -source dmit-news -fixtures docs/deals/fixtures/dmit-news.json -extract
go test ./test -run '^TestDeals'
```

`-agent` 通过 `DEALS_LLM_URL` 和 `DEALS_INTERNAL_TOKEN` 提交异步任务，等待结果并打印时间线，不和 `-fixtures` 混用。`fixtures/dmit-news.json` 模拟 RSS、静态索引和两次下钻；`fixtures/sources.json` 包含其余十个来源的合成小样本。它们用于复现选择器、条目归并和模型行为，不代表当前在售价格。`index_url` 配合 `item_selector` 可补充 RSS 未覆盖的公告，按目标 URL 去重。`-extract` 每次预览最多处理首批 12 条，`pending` 表示剩余或需重试的候选。

Python 测试按 `llm/tests/webssh/` 和 `llm/tests/deals/` 分组，在 `llm/` 下运行 `python -m pytest`。

用 NodeSeek、LET、五六家不同类型的官网和两三个官方频道试跑，再通过配置扩展到数十家商家。验收至少覆盖：

1. 一篇帖子里的多个套餐正确拆分，同一活动跨来源只展示一条，原文均可回查。
2. 首购价、续费价和付款周期准确展示；网友分享可见且核验状态清楚。
3. 重启补跑和重复执行不产生重复记录；单源失败不误下架。
4. AFF 转换能到达同一套餐并保留优惠码；非白名单商家和不匹配的链接使用原商品直链。
5. 桌面和手机上，优惠页的导航、间距、卡片和分页与现有页面一致。
6. 拆包后，WebSSH 的现有接口、SSE 和 API 池挂载通过回归。Deals 只使用自己的模型配置；私有 API 缺失或请求失败时，候选可重试，WebSSH 仍能正常工作。
7. LET 旧帖因回复排到新帖前面时，Agent 仍收到首帖发布时间和核验时间，过期优惠不会再次公开。
