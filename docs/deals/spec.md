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

公开来源请求统一使用桌面 Chrome 的 User-Agent。论坛和 Telegram 按来源窗口增量采集，官网默认跟随上新周期。各来源独立记录进度和失败。商家由一手来源或社区报价的实际链接自动登记。没有启用的一手来源、追踪活动或待补货套餐时，自动商家可回收；人工确认和停用记录保留。

## LLM 模块拆包与配置

Deals 接入前，先把现有扁平的 `llm/` 按业务拆包，通过 WebSSH 回归后再新增 Deals：

- `llm/main.py`：保留 FastAPI 应用入口，负责挂载各自的路由；Docker 继续使用 `uvicorn main:app`。
- `llm/webssh/`：归拢现有 WebSSH 路由、会话、工作流、MCP 工具及模型配置。保留 `/new`、`/chat`、`/stop`、`/close` 的接口和 SSE 契约，也保留用户提供的 `llmApi` 和免费 API 池。拆包后，`APIS_CONFIG_PATH=apis.json` 仍从应用根目录读取，兼容现有 `/app/apis.json` 挂载。
- `llm/deals/`：提供仅供 Go 调用的内网提取入口，独立维护优惠提取工作流、模型客户端和配置。

Deals 使用站主配置的私有 OpenAI 兼容 API，通过部署环境注入 `DEALS_LLM_BASE_URL`、`DEALS_LLM_API_KEY` 和 `DEALS_LLM_MODEL`。这些配置由服务端管理，与 WebSSH 的用户配置、免费 API 池和额度分开。私有 API 未配置或暂时不可用时，Go 保留待提取的候选以便重试；WebSSH 可独立启动和使用。

## Agent、核验与发布

Go 复用 `internal/common/cron.go` 每分钟检查到期任务。SQLite 持久化候选哈希、上新截止时间、活动、套餐、价格、证据和下次复查时间。每次上新最多取 12 个候选，复查最多取 24 个到期活动。所有来源统一通过 `POST /internal/deals/tasks` 持久化接收整批任务，Go 每 3 秒同步增量事件，终态后获取结果、校验条目版本和证据，事务提交成功再确认回收。人工下架优先于尚未返回的复查结果。

提取请求携带本次核验时间和可取得的首帖发布时间。Agent 用首发时间或首帖中明确注明的更新日期解释「今天」「明天」等相对日期，再用核验时间判断活动是否过期。仅有新回复的旧帖不重新提取；缺少日期依据时不补造截止时间。

每个套餐记录商家、套餐标识、机房、配置、**实付金额和周期**、续费价、优惠码、适用条件、截止时间、购买链接和来源证据。原文没写的字段留空；首购价和续费价分别记录。

- **来源与核验状态独立。** 官方页面能核对价格和付款条件时，标「已核验」并显示核验时间。只有网友帖子、但套餐、价格和付款周期明确且有原文链接时，也可以公开为「网友分享 · 未核验」。
- **同一活动合并。** 以商家、活动名、期次和券码归并。套餐、机房和账期是活动下的价格明细，通用券或全场折扣无需固定单价。
- **可用性按证据更新。** 部分售罄保留活动，全部售罄隐藏并继续检查库存。未核验达到隐藏阈值时暂时隐藏；超过 30 天、明确活动结束、优惠码失效或人工下架即停止追踪。普通调价不重置活动期次。

## AFF 链接

AFF 在后台商家档案中独立配置，记录官方购买域名、站主的推广标识、商家支持的链接格式和真实样例。

Agent 负责识别购买链接，并参考商家后台示例为新格式提出转换规则。**Go 只应用已验证的规则**，支持追加或替换推广参数、生成带目标地址的推广链接。转换后必须保留原套餐、机房、付款周期和优惠码。无法确认推广链接能直达对应套餐时，购买按钮使用原商品直链。

数据库保存原购买链接和来源证据；对外返回列表时生成推广链接。更新 AFF 配置即可应用到历史优惠，无需重新采集。前端在对应按钮旁标注「推广链接」，并提供独立的原文链接。

## 前端

在现有导航「搜索」旁增加「VPS 优惠」。Nuxt `/deals` 使用 Go 的 `GET /api/deals` 分页接口，支持 `q`、`region`、`billing_months`、`source`、`page` 和 `page_size`，视觉沿用站内现有样式：

- 参考 Looking Glass：28px 细字标题、16px 留白、无阴影 `el-card`、现有青绿色主题。
- 参考高级搜索：复用 Element Plus 控件和 `reactive-pagination.vue`，支持按关键词、机房、付款周期和来源筛选。
- 卡片优先显示套餐和实付价，例如 `$12.99 / 年`，下面展示配置、续费条件、来源标签及核验时间。手机端筛选项换行、卡片单列，加载和空状态沿用站内样式。

## 部署配置

在部署目录的 `.env` 中设置 `DEALS_ENABLED=1`，并为 LLM 容器提供 `DEALS_LLM_BASE_URL`（OpenAI 兼容地址，通常以 `/v1` 结尾）、`DEALS_LLM_API_KEY` 和 `DEALS_LLM_MODEL`。为 Go 和 LLM 配置同一个专用 `DEALS_INTERNAL_TOKEN`；Compose 默认通过 `http://llm:18000` 访问异步任务接口。重建 `backend` 和 `llm` 容器以应用环境变量。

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

`GET /api/admin/deals/sources` 下载当前来源，`POST /api/admin/deals/sources` 上传整份 JSON（管理员 Bearer 认证，`multipart/form-data` 的 `file`，最大 1 MiB）。顶层只需 `sources` 数组，导出不包含商家档案、开关、用量和凭据。未知字段、重复 ID、域名冲突或无效选择器会拒绝导入，保留原配置。

导入是**全量替换来源**。成功后无需重启，旧任务中断，新任务使用新配置。未列出的源停止采集；删除来源或改变其工作流、选择器等采集规则会清除该源的候选和游标。只改名称或间隔不清空候选。保留同 ID 的启停开关、累计用量、活动、证据和价格历史。上传 `{"sources":[]}` 可清空来源。旧库启动或上传旧清单时，将 `merchants` 和 `merchant` 绑定一次性迁入 SQLite 商家档案及来源的 `official_host`，保留原 ID；旧备份不能覆盖已迁移或后台确认的资料。跨库搬迁商家档案需备份数据库。

- `sources`：`id`、`name`、`kind` 必填；非邮件使用公开 HTTPS `url`。`forum` 用于跨订阅按主题去重，`categories` 过滤 RSS 分类。
- `page` 默认按入口域名登记，邮件默认按已认证发件域归属。可选 `official_host` 表示管理员已确认渠道所属的官网，例如商家 RSS、官方 Telegram 或不同发信域的邮件。不填时 Telegram 和普通 RSS 按社区来源处理。`hosts` 用于 Go 采集的额外主机；一手网页来源上的 `hosts` 也确认这些域名归同一商家。普通社区来源无需列出外链域名。
- 后台「商家注册表」支持 `profile` 完整编辑名称、附加域名、别名、已确认论坛账号、商品参数及 AFF 样例；`merge` 将 `key` 并入 `target`，保留原活动、套餐、价格历史和去重键。停用商家和冲突 AFF 规则不能合并。
- `campaign_name`：可选，仅用于明确属于单个活动的商家 `page` 专页。论坛、Telegram 等引用同一官网 URL 作为证据时共用该名称，期次和券码仍独立。承载多个活动的入口请留空。
- `interval` 控制轮询频率，至少 `1m`；未设置时官网页及商家 RSS 跟随上新周期，其余默认 `5m`。`workflow` 是来源的 Markdown 操作步骤（上限 16,000 字节），按任务生成独立虚拟 `SKILL.md`。`max_fetch` 是跟进页面预算（默认 4，最大 4）。`image_hosts` 可添加图片域名，海报识别需图文模型。`browser` 允许 Agent 使用 Playwright MCP。历史清单的 `views` 仅兼容读写，不再触发点击。

| `kind` | `item_selector` | `content_selector` |
|---|---|---|
| `page` | 作为页面结构提示传给模型，例如 `article.sn-plan`，由一个任务提取整页 | 无 `item_selector` 时用作结构提示 |
| `forum` | 主题链接 | 首帖正文 |
| `rss` | 订阅按 XML 条目解析；只有额外配置 `index_url` 才填写索引页公告链接选择器 | 跟进文章或首帖的正文 |
| `telegram` | 含 `data-post` 的消息容器 | 单条消息内的正文和海报 |
| `email` | 不使用 CSS，按 `senders` 匹配 | 由 MIME 解析 |

示例仅配置 11 个公开来源。GreenCloud 的选择器只通过离线样本验证，实站曾返回 403。邮箱发件规则和 AFF 应按实际站点或账号配置。

### 可选：收信

在部署环境配置 `DEALS_IMAP_ADDR`（如 `imap.example.org:993`）、`DEALS_IMAP_USER`、`DEALS_IMAP_PASSWORD`（应用密码）、`DEALS_IMAP_FOLDER`（默认 `INBOX`）和 `DEALS_IMAP_AUTHSERV`（收件服务生成的第一条 `Authentication-Results` 中分号前的认证服务器 ID）。收件服务应覆盖伪造的同名认证头。在自定义清单的 `sources` 数组追加以下形式的来源，替换为确切的订阅发件地址：

```json
{"id":"vendor-newsletter","name":"商家订阅","kind":"email","senders":["newsletter@example.org"],"interval":"5m","workflow":"1. 只接受明确群发、公开且可重复使用的 VPS 促销，排除个人及一次性券。\n2. 核对原文、海报和截止日期，标记 public_promotion，证据使用原始 email: 编号。\n3. 不访问个性化链接，无法判断公开性时跳过。"}
```

首次回看 7 天；按邮箱、目录、UIDVALIDITY 和 UID 断点续收。使用只读模式与 BODY.PEEK，不更改已读状态。信件在本地解析，模型接收筛选后的内容和图片；建议指定仅存放商家营销邮件的目录。发件认证不通过或无法识别的邮件跳过。邮件来源不提供邮箱原文链接。

网关等待非流式响应超时时，可在部署 `.env` 设置 `DEALS_LLM_STREAM=1` 并重建 `llm`。仅改变 Deals 与模型之间的通信方式，需网关支持 OpenAI SSE 和 `stream_options.include_usage`；默认关闭。无论是否开启流式响应，任务提交均异步返回 HTTP 202。

### 模型思考强度

在「个人中心 → 优惠管理 → Agent 任务与执行时间线」选择思考强度并保存。管理员也可向 `POST /api/admin/deals` 发送 `{"action":"reasoning","key":"low"}`。可选 `none`、`minimal`、`low`、`medium`、`high`、`xhigh`、`max`，具体取决于模型支持。`none` 是显式关闭，`default` 则跟随 `DEALS_LLM_REASONING_EFFORT`；环境变量也为空时不发送该参数。

后台设置保存在 SQLite，导入来源不会覆盖。新建任务和手动重试读取当前设置，已入队的任务保留入队时的覆盖值。调整后台设置无需重启；修改部署默认值需要重建 `llm`。若长时间等待首个正文，可先尝试 `low`。

纯文本模型可设 `DEALS_EXTRACT_TEXT_ONLY=1`。Agent 不发送图片或浏览器截图，拒绝图片引用。带图邮件、图片为主且正文不足 20 个字符的候选保留待重试。

### Deep Agent 配置

1. 保持 `DEALS_LLM_BASE_URL`、`DEALS_LLM_API_KEY`、`DEALS_LLM_MODEL` 使用同一私有模型。Compose 读取部署目录 `.env`，`DEALS_INTERNAL_TOKEN` 供 Go 和 Python 内网通信。
2. 在 `.env` 填写 `DEALS_FETCH_MCP_URL`、`DEALS_FETCH_MCP_TOKEN`、`DEALS_PLAYWRIGHT_MCP_URL`、`DEALS_PLAYWRIGHT_MCP_TOKEN`。使用 [ModelScope Fetch](https://www.modelscope.cn/mcp/servers/@modelcontextprotocol/fetch) 和 [Microsoft Playwright MCP](https://github.com/microsoft/playwright-mcp) **实例的连接地址**，不是详情页。默认读取 [独立配置模板](../../deploy/llm/deals-mcp.example.json)。若实例使用 SSE、不同认证头、无需令牌或自部署，复制为 `deploy/llm/deals-mcp.json`，设 `DEALS_MCP_FILE=./llm/deals-mcp.json`，修改 `transport`、`url`、`headers`；无认证时删除对应 `headers`。未填占位符的工具视作未配置。
3. 所有启用的来源均使用 Agent。升级时同时更新 Go 和 Python，保留任务目录及 SQLite。历史对照任务会被取消，不能发布；如需暂停某一来源，使用后台来源开关。
4. 在部署目录执行 `docker compose -f docker-compose.yml.server -f docker-compose.yml.dev up -d llm backend`。dev 连接线上 MCP，无需额外启动浏览器容器。进入「优惠管理 → Agent 任务与执行时间线 → 检查 MCP」检查认证和工具列表，再用单源预览验收实际页面。
5. Python 使用单进程、单执行器，`./llm/data` 挂载到 `/app/data`，保存任务、事件、证据与 LangGraph SQLite 断点。不要启动多个 worker 共享该目录。入队上限 64，排队超过 30 分钟不执行；单次 MCP 最多 45 秒，模型请求超时 150 秒。`DEALS_AGENT_TIMEOUT=600` 为整任务秒数，`DEALS_AGENT_TOKENS=120000` 为任务推理前检查的 token 上限。正在执行的调用可能超出阈值。后台区分 10 秒心跳、45 秒失联和 120 秒无进展，支持取消及仅重试未通过的条目。

Agent 通过 LangChain MCP 适配器直接使用服务端的工具名、说明和参数。`page` 源用原生 `fetch` 读取整页，截断时可用 `start_index` 续读。旧 Skill 如使用 `use_selector`、`browser` 或 `check_coupon`，请改用原生工具，见[示例清单](sources.example.json)。订阅及邮件保留增量发现，每批最多 10 条、邮件最多 5 封，按图片和字节限制拆分。复查按商家及来源组批。

公开读取按任务从入口和原文中的精确 HTTPS 链接逐跳授权，最多四跳，仍受 `max_fetch` 限制；不开放同域任意路径，不跟进邮件原文链接。Go 按条目重建路径，不能借同批其他帖子的证据。动态发现不会授予官方身份、AFF 或购物车权限。Python 预检 DNS 并拒绝非公网地址；远程 MCP 的实际 DNS、重定向和浏览器子资源必须另由服务端网络出口限制，客户端无法替代。

`browser: true` 时，同一任务复用 Playwright 会话，由模型自行调用 `browser_navigate`、`browser_snapshot`、`browser_select_option` 等工具。使用快照中的元素引用选择下拉项、选项卡或单选项，操作后重新取快照作为证据。程序校验访问范围、记录工具用量与原始证据，不开放任意脚本、文件操作或下单。托管端应使用桌面 UA、独立会话及受限网络出口；若 Fetch 无法设置 UA，可在 MCP 配置顶层加入 `browser_only_hosts` 域名数组，限定这些站点只走浏览器。

管理接口 `GET /api/admin/deals/tasks` 返回最近 100 条任务；`GET /api/admin/deals/mcp-health` 探测 MCP；`POST /api/admin/deals` 可用 `{"action":"cancel","key":"任务 ID"}` 或 `retry`。只向管理员提供脱敏时间线，不返回原始模型输入和断点。

### 商品标识与匿名验券

- 商家档案 `product_params`：按优先级列出原商品链接中已存在的稳定商品参数，如 `["bundle","plan_id"]`。其后依次尝试已确认 AFF 规则的商品参数、常见商品参数（保留旧 `pid:` 标识）、有原文依据的 SKU、独立商品详情地址和套餐名。原套餐再次匹配时保留原业务键和已有商品标识，不重建价格历史。
- 商家档案 `public_params`：邮件可保留的其他公开结算参数，如 `["term","dc"]`。两组参数均受隐私过滤，也不能被 AFF 参数覆盖。商品参数只用于识别，不代表页面实际选中的账期。
- 默认关闭验券。来源须绑定商家，设置 `"browser":true,"cart":true`，并在 [MCP 配置](../../deploy/llm/deals-mcp.example.json) 顶层 `cart_hosts` 中逐个授权实际商品及购物车主机。仅 `review` 批次可试券，邮件采集不开放。部署前应确认浏览器上下文隔离、网络出口及匿名表单行为。
- Go 提供去推广的原 `purchase_url`、套餐、地区、币种、账期和公开券码。Python 只为满足条件的套餐提供 `cart_context`，不拼接商城路由。Agent 根据网页与 Skill 选择原生操作，在商品页或匿名购物车核验；需要登录、个人信息、下单、支付、无法确认隔离或控件含义时停止。
- 试券使用 `review.coupons[]` 关联套餐与前后 `evidence_id`。Go 校验同任务、同隔离上下文、原商品入口、快照父链、连续引文和结算条款，按十进制精确比较整期金额。页面可原地改价，也可跳转到其他授权主机。只有明确失效且覆盖全部套餐才结束整场活动；门槛不足、用户资格不符和证据不全按未核验处理，售罄继续追踪。
- 后台「Agent 任务 → 时间线」展示逐套餐验券结果、可核实的前后实付、币种与账期。完整快照和断点仅在 Python 任务期间暂存，Go 对账后 ACK 清理。后台不展示购物车正文、会话或券码输入内容。

补充商家 AFF 时，可用真实的商品直链和对应推广链接请求内网 `POST /internal/deals/affiliate-rule`（字段 `example_product`、`example_result`，用 `DEALS_INTERNAL_TOKEN` 作 Bearer 认证）。核对草稿确实直达同一套餐后，将返回的 `rule` 填入对应商家的 `affiliate`。Go 启用清单时会校验转换后的链接能复现确认样例。

## 验收

单源预览使用内存 SQLite，默认只采集，官网页仅登记入口。`-fixtures` 可为 RSS、论坛、Telegram 指定 URL→正文样本，采集器不访问真实网络。官网发现需要 `-agent`。

```sh
go run ./cmd/deals-preview -config docs/deals/sources.example.json -source racknerd-sale
go run ./cmd/deals-preview -config docs/deals/sources.example.json -source racknerd-sale -agent
go run ./cmd/deals-preview -config docs/deals/sources.example.json -source let-offers -fixtures docs/deals/fixtures/sources.json
go run ./cmd/deals-preview -config docs/deals/sources.example.json -source dmit-news -fixtures docs/deals/fixtures/dmit-news.json
go test ./test -run '^TestDeals'
```

`-agent` 通过 `DEALS_LLM_URL` 和 `DEALS_INTERNAL_TOKEN` 提交异步任务，等待结果并打印时间线，不和 `-fixtures` 混用。`fixtures/dmit-news.json` 模拟 RSS、静态索引和两次下钻；`fixtures/sources.json` 包含其余十个来源的合成小样本。它们用于复现选择器、条目归并和模型行为，不代表当前在售价格。`index_url` 配合 `item_selector` 可补充 RSS 未覆盖的公告，按目标 URL 去重。`-agent` 每次预览最多处理首批 12 条，`pending` 表示剩余或需重试的候选。

Python 测试按 `llm/tests/webssh/` 和 `llm/tests/deals/` 分组，在 `llm/` 下运行 `python -m pytest`。

用 NodeSeek、LET、五六家不同类型的官网和两三个官方频道试跑，再通过配置扩展到数十家商家。验收至少覆盖：

1. 一篇帖子里的多个套餐正确拆分，同一活动跨来源只展示一条，原文均可回查。
2. 首购价、续费价和付款周期准确展示；网友分享可见且核验状态清楚。
3. 重启补跑和重复执行不产生重复记录；单源失败不误下架。
4. AFF 转换能到达同一套餐并保留优惠码；非白名单商家和不匹配的链接使用原商品直链。
5. 桌面和手机上，优惠页的导航、间距、卡片和分页与现有页面一致。
6. 拆包后，WebSSH 的现有接口、SSE 和 API 池挂载通过回归。Deals 只使用自己的模型配置；私有 API 缺失或请求失败时，候选可重试，WebSSH 仍能正常工作。
7. LET 旧帖因回复排到新帖前面时，Agent 仍收到首帖发布时间和核验时间，过期优惠不会再次公开。
