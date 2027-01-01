# VPS 优惠采集与展示规格

## 目标

在 Lolicon VPS 主页 `/` 定期发布 VPS 优惠活动，覆盖商家一手发布和网友二手分享，让用户看清**实付金额、付款周期、续费条件、信息来源和核验状态**。对 AFF 白名单内的商家，在能够直达对应套餐时使用站主的推广链接。完整目标和验收场景见[实施计划](workflows-plan.md)。

## 采集来源

| 来源 | 采集方式 | 来源标记 |
|---|---|---|
| 论坛与其他 RSS/Atom | 只读取订阅自带标题、正文、日期、链接和图片。按 GUID、Atom ID 或规范原帖地址首次入池，正文编辑、回复、海报和分类变化不重新采集 | 已确认账号标「商家发布」，其余标「网友分享」 |
| 固定数十家商家官网 | 为每家配置活动页、公告页或特价商品页；Go 先抓取页面并按内容指纹检测变化，变化后才交给 Agent 检查价格、库存和活动正文 | 「官网」 |
| 商家官方 Telegram | 登记经官网链接或人工确认的公开公告频道；按消息 ID 增量读取，保留单条消息链接 | 「官方 Telegram」 |
| 商家邮件 | 现有邮箱 IMAP over TLS 只读拉取，按发件地址与可信收件服务的 DMARC 结果筛选 | 官方邮件，展示脱敏摘录 |

公开来源请求统一使用桌面 Chrome 的 User-Agent。RSS 每帖一次，Telegram 按消息增量采集，官网默认跟随上新周期并由 Go 抓取清洗后的正文、链接和图片地址计算内容指纹；内容未变化或抓取失败时不调用 Agent，首次或内容变化才生成新的发现候选。纯前端渲染站点配置返回数据的 API 地址作为 `page` 来源即可。各来源独立记录进度和失败。商家由一手来源或社区报价的实际链接自动登记。新商家 ID 按公共后缀表计算注册域，例如 `billing.example.co.uk` 对应 `auto:example.co.uk`。旧子域自动档案启动时合并，保留旧键、价格历史、禁用状态及人工资料；规则冲突留给管理员处理。没有启用的一手来源、追踪活动或待补货套餐时，自动商家可回收；人工确认和停用记录保留。

## LLM 模块拆包与配置

Deals 接入前，先把现有扁平的 `llm/` 按业务拆包，通过 WebSSH 回归后再新增 Deals：

- `llm/main.py`：保留 FastAPI 应用入口，负责挂载各自的路由；Docker 继续使用 `uvicorn main:app`。
- `llm/webssh/`：归拢现有 WebSSH 路由、会话、工作流、MCP 工具及模型配置。保留 `/new`、`/chat`、`/stop`、`/close` 的接口和 SSE 契约，也保留用户提供的 `llmApi` 和免费 API 池。拆包后，`APIS_CONFIG_PATH=apis.json` 仍从应用根目录读取，兼容现有 `/app/apis.json` 挂载。
- `llm/deals/`：提供仅供 Go 调用的内网提取入口，独立维护优惠提取工作流、模型客户端和配置。

Deals 使用站主配置的私有 OpenAI 兼容 API，通过部署环境注入 `DEALS_LLM_BASE_URL`、`DEALS_LLM_API_KEY` 和 `DEALS_LLM_MODEL`。这些配置由服务端管理，与 WebSSH 的用户配置、免费 API 池和额度分开。私有 API 未配置或暂时不可用时，Go 保留待提取的候选以便重试；WebSSH 可独立启动和使用。

## Agent、核验与发布

Go 复用 `internal/common/cron.go` 每分钟检查到期任务。SQLite 持久化候选哈希、上新截止时间、活动、套餐、价格、证据和下次复查时间。每次上新最多取 12 个候选，复查最多取 24 个到期活动。所有来源统一通过 `POST /internal/deals/tasks` 持久化接收整批任务。Go 每 3 秒同步增量事件，排队超过 30 秒的任务约每 10 秒查询一次。普通轮询不读取原文和图片；每次最多取 128 条事件，收齐后才处理终态结果。校验条目版本和证据，业务事务提交成功后再确认回收。人工下架优先于尚未返回的复查结果。

复查前批量读取套餐、来源开关和证据。可从活动页、原帖、商品或匿名购物车直链开始，没有链接时使用商家官网首页。没有可用入口或来源停用时顺延。AI 判断活动、库存、价格和券码；Go 按任务中的活动版本与套餐 ID 写入结果，不用关键词或引文正则重判。`inventory` 只更新部分库存，不刷新整场活动的确认时间。

复查未通过时不刷新确认时间，隐藏和超过 30 天停追的规则照常执行。`unknown`（证据不足）按复查周期重试；`transient`（临时故障）取该周期与 15 分钟的较短者；`budget`（超预算）取两倍周期与 30 分钟的较长者。连续失败逐次翻倍，最多为 24 小时或配置周期中的较长者。核验成功后清零；管理员仍可提前复查。

上新和复查分别最多保留 6 个自动在途批次，满载时留在候选或到期活动表。复查按同商家、同来源、输入字节数、活动数和套餐数分批。100 个套餐是合批参考值，超过时整场单独提交，价格、库存及验券结论仍按同一修订号落库。上新失败从 15 分钟开始翻倍退避，最长 24 小时。输入格式或模型参数被拒时，混合批次先拆单，单项仍被拒则暂停自动重试，可在修正后手动重试。候选换版、活动更新或人工复查可解除暂停。

Agent 根据订阅提供的发布时间、原文和核验时间解释相对日期，不把顶帖时间当作首发日期。订阅摘要不足时可由 Agent 访问原帖。采集去重不影响失败任务重试或已发布活动的独立复查。官网来源的健康状态由 Go 抓取维护，Agent 发现失败通过候选退避重试、任务监控和积压检测处理。

每个套餐记录商家、套餐标识、机房、配置、**实付金额和周期**、续费价、优惠码、适用条件、截止时间、购买链接和来源证据。原文没写的字段留空；首购价和续费价分别记录。

- **来源与核验状态独立。** 官方页面能核对价格和付款条件时，标「已核验」并显示核验时间。只有网友帖子、但套餐、价格和付款周期明确且有原文链接时，也可以公开为「网友分享 · 未核验」。
- **同一活动合并。** 上新先查询商家目录，AI 根据实际促销、期次和结算条件关联已存在的活动和套餐。标题翻译、商品链接表现或价格变化不代表新活动。新记录仍按商家、活动名、期次和券码生成业务键。套餐、机房和账期是活动下的价格明细，通用券或全场折扣无需固定单价。
- **可用性按证据更新。** 部分售罄保留活动，全部售罄隐藏并继续检查库存。未核验达到隐藏阈值时暂时隐藏；超过 30 天、明确活动结束、优惠码失效或人工下架即停止追踪。普通调价不重置活动期次。

### 商家活动查询与历史归并

Go 提供只读 Streamable HTTP MCP：`POST /internal/deals/mcp`。Python 使用 `DEALS_INTERNAL_TOKEN` 和 `DEALS_CATALOG_MCP_URL`（默认 `http://backend:12345/internal/deals/mcp`）直连，不需要修改外部 MCP 配置。后台 MCP 检查可查看“活动查询”。仅 `discover`、`extract` 使用；邮件只能查绑定商家，复查和 `cmd/deals-preview` 的独立内存库不引用线上目录。

- `search_campaigns(domain, coupon?, source_url?, page?)` 按实际观察到的商家注册域查找，包含隐藏、售罄和终态，支持按券码或公开来源过滤。每页 20 场，每场至多 3 条样例。
- `get_campaign(domain, campaign_id, page?)` 按每页 20 条返回完整套餐条款。两者页码从 1 开始，按 `next_page` 继续。历史记录不作为本轮证据，也不授权新站点。
- 已有套餐回传 `campaign_id`、`offer_id`，条款和库存未变时用 `unchanged: true` 只挂证据。新增套餐只传 `campaign_id`，真正的新活动或新期次不传两个 ID。执行器独立记录查询返回的 ID 和版本，ACK 清理。Go 在发布事务检查商家、活动版本、券码、期次、套餐归属和结算维度。查询失败、非法引用、查询后发生并发新增或版本过时则重试，不能转成新增。

历史数据不在启动时自动合并。管理员根据目录查询核对重复记录后，向 `POST /api/admin/deals` 提交映射。例如把活动 11 的套餐 52 并入活动 10 的套餐 49：

```json
{"action":"consolidate","id":10,"duplicates":{"52":49},"revisions":{"10":3,"11":1},"apply":false}
```

默认只验证；`apply: true` 才事务执行并审计。每次指定一场保留活动，可合并同场或跨场明细。保留目标条款、原始证据和价格点的比较口径，重新计算库存并更新版本，空活动保留原键停追。不同商家、不同期次、不同券码、结算维度冲突、终态或版本不符时拒绝整批。

## AFF 链接

商家档案只需填原始推广链接和自然语言规则。例如：

```json
{"affiliate":{"url":"https://shop.example.org/?aff=123","rule":"把 aff 参数加到商品直链上，替换已有 aff，保留套餐、地区、账期和优惠码。"}}
```

`extract` 和 `discover` 收到按注册域组织的 `affiliates`，在同一轮返回原始 `purchase_url` 和可选的 `affiliate_url`。Go 分开保存，不改写 URL。复查和比价使用原链。未配置、结果不确定、规则已改或关闭时，网页使用直链；下次提取再生成推广链接。旧样例自动转为说明和原始推广链接。

## 前端

主页标题为「主页」，下方使用 Element Plus 分段控件切换「VPS 优惠」和「测试记录」，默认展示优惠。右侧网站信息及服务器状态固定在主页展示，不随标签切换重建或隐藏。旧地址 `/deals` 跳转到主页，侧边栏只保留「主页」入口。优惠列表使用 Go 的 `GET /api/deals` 分页接口，支持 `q`、`region`、`billing_months`、`source`、`page` 和 `page_size`，视觉沿用站内现有样式：

- 参考 Looking Glass：28px 细字标题、16px 留白、无阴影 `el-card`、现有青绿色主题。
- 参考高级搜索：复用 Element Plus 控件和 `reactive-pagination.vue`，支持按关键词、机房、付款周期和来源筛选。
- 优惠列表传 `group_by=merchant`，按筛选后的商家分页，每页 10 家。`total` 为商家数，活动按 `merchant_id` 连续返回，`merchant_total` 为该商家匹配的活动数。商家按最新一场活动的首次发现时间倒序，卡内同样按首次发现时间倒序，复查或调价不改变顺序。
- 商家卡默认展示最新两场活动的摘要。展开商家时保留筛选条件，改用 `merchant_id` 按活动分页；点击某场活动查看套餐、续费条件、价格历史、核验及来源。手机端筛选项换行、卡片单列，加载和空状态沿用站内样式。
- 测试记录每页 10 条。

## 部署配置

在部署目录的 `.env` 中设置 `DEALS_ENABLED=1`，并为 LLM 容器提供 `DEALS_LLM_BASE_URL`（OpenAI 兼容地址，通常以 `/v1` 结尾）、`DEALS_LLM_API_KEY` 和 `DEALS_LLM_MODEL`。为 Go 和 LLM 配置同一个专用 `DEALS_INTERNAL_TOKEN`；Compose 默认通过 `http://llm:18000` 访问异步任务接口。重建 `backend` 和 `llm` 容器以应用环境变量。

新库没有采集来源。管理员在「个人中心 → 优惠管理 → 来源与采集状态」上传[示例清单](sources.example.json)或自定义文件。生产服务仅从 SQLite 恢复配置。`DEALS_ENABLED=0` 时可先导入和停用指定来源，定时任务在开关开启后运行。

| 后端变量 | 默认 | 用途 |
| --- | --- | --- |
| `DEALS_UPDATE_INTERVAL` | `30m` | 增量上新水位；官网与商家 RSS 默认轮询 |
| `DEALS_COLLECT_INTERVAL` | `5m` | 来源采集调度周期 |
| `DEALS_PUBLISH_INTERVAL` | `5m` | 候选消费（Publish）调度周期 |
| `DEALS_RECHECK_INTERVAL` | `6h` | 复查活动与库存 |
| `DEALS_HIDE_AFTER` | `168h` | 暂时隐藏阈值，小于 `720h` |
| `DEALS_DAILY_TOKENS` | `0` | 每 UTC 日按模型返回的 usage 计量；0 不限制 |
| `DEALS_NOTIFY_URL` | 空 | Apprise 接收地址，配合 `config.json` 的 `appriseUrl` |

表中时长使用 Go 时长格式，最小 `1m`。`DEALS_COLLECT_INTERVAL` 和 `DEALS_PUBLISH_INTERVAL` 分别控制采集与 Publish 两个独立定时入口；来源仍按各自 `NextPoll` 到期轮询，Publish 可消费水位仍由 `DEALS_UPDATE_INTERVAL` 决定。个人中心管理员「优惠管理」Tab 使用以下管理员 Bearer 接口：

- `GET /api/admin/deals`：来源健康、全局商家追踪数 `Tracking` 和库存追踪数 `Stock`、设置与近期操作。统计不受列表筛选影响。`POST` 仍处理管理操作。
- `GET /api/admin/deals/campaigns`：所有状态的活动摘要。`q` 按商家或标题做字面量包含匹配，`state` 按活动状态、`source` 按任一套餐的证据类别筛选。`page` 从 1 开始，`page_size` 默认 10、最大 50，按最近变化时间和 ID 倒序，响应包含 `data`、`total`、`page`、`page_size`。
- `GET /api/admin/deals/campaigns/{id}`：展开单场活动时读取套餐、比价历史、证据及 `paths`，不存在返回 404。邮件内部定位符和作者不返回。前端与后端应同步更新，概览不再内嵌全部活动和详情。

### 来源配置与导入

`GET /api/admin/deals/sources` 下载当前来源，`POST /api/admin/deals/sources` 上传整份 JSON（管理员 Bearer 认证，`multipart/form-data` 的 `file`，最大 1 MiB）。顶层只需 `sources` 数组，导出不包含商家档案、开关、用量和凭据。未知字段、重复 ID、域名冲突或无效选择器会拒绝导入，保留原配置。

导入是**全量替换来源**。成功后无需重启，旧任务中断，新任务使用新配置。未列出的源停止采集；来源删除或采集规则变化时清理受影响的候选和游标，保留已处理 RSS 的去重记录。仅修改 RSS 工作流时沿用原候选。只改名称或间隔不清空候选。保留同 ID 的启停开关、累计用量、活动、证据和价格历史。上传 `{"sources":[]}` 可清空来源。旧库启动或上传旧清单时，将 `merchants` 和 `merchant` 绑定一次性迁入 SQLite 商家档案及来源的 `official_host`，保留原 ID；旧备份不能覆盖已迁移或后台确认的资料。跨库搬迁商家档案需备份数据库。

- `sources`：`id`、`name`、`kind` 必填；非邮件使用公开 HTTPS `url`。新增论坛只需配置 `kind: "rss"` 和订阅地址。可选 `forum` 用于官方账号匹配和跨订阅共享条目标识。不同订阅也按规范原帖地址去重。旧 `kind: "forum"` 同样按订阅解析，原 HTML 列表地址需改为 RSS/Atom。RSS/Atom 可选 `categories` 作为条目级分类白名单，忽略大小写和首尾空格后精确匹配；不配置或为空时不过滤，配置后没有分类或未命中的条目不创建候选。
- `page` 默认按入口域名登记，由 Go 直接抓取 HTML 并按清洗后的内容判断变化；纯前端渲染页面填写返回数据的 API 地址。邮件默认按已认证发件域归属。可选 `official_host` 表示管理员已确认渠道所属的官网，例如商家 RSS、官方 Telegram 或不同发信域的邮件。不填时 Telegram 和普通 RSS 按社区来源处理。`hosts` 用于 Go 采集的额外主机；一手网页来源上的 `hosts` 也确认这些域名归同一商家。普通社区来源无需列出外链域名。
- 后台「商家注册表」支持 `profile` 完整编辑名称、附加域名、别名、已确认论坛账号、商品参数及 AFF 规则；`merge` 将 `key` 并入 `target`，保留原活动、套餐、价格历史和去重键。停用商家和冲突 AFF 规则不能合并。
- `campaign_name`：可选，仅用于明确属于单个活动的商家 `page` 专页。论坛、Telegram 等引用同一官网 URL 作为证据时共用该名称，期次和券码仍独立。承载多个活动的入口请留空。
- `interval` 控制轮询频率，至少 `1m`；未设置时官网页及商家 RSS 跟随上新周期，其余默认 `5m`。`workflow` 是来源的 Markdown 操作步骤（上限 16,000 字节），按任务生成独立虚拟 `SKILL.md`。`max_fetch` 未填或为 0 时每批默认 64 次页面访问；显式配置 1–64 时按条目累加，每批最多 64 次。`image_hosts` 可添加图片域名，海报识别需图文模型。旧导出中的 `browser`、`cart`、`views`、`index_url` 导入时忽略且不再导出；RSS 来源的旧正文和列表选择器也会清空。

| `kind` | `item_selector` | `content_selector` |
|---|---|---|
| `page` | 作为页面结构提示传给模型，例如 `article.sn-plan`，由一个任务提取整页；也是 Go 变化检测的次选区域 | 优先作为 Go 变化检测的内容区域；未配置或页面中匹配不到时依次回退 `item_selector` 和整页 `body` |
| `rss` | 不使用选择器；可选 `categories` 白名单按条目 `<category>` 过滤 | 直接解析 XML 条目 |
| `telegram` | 含 `data-post` 的消息容器 | 单条消息内的正文和海报 |
| `email` | 不使用 CSS，按 `senders` 匹配 | 由 MIME 解析 |

示例仅配置 11 个公开来源。GreenCloud 的选择器只通过离线样本验证，实站曾返回 403。邮箱发件规则和 AFF 应按实际站点或账号配置。

### 商家配置与导入

`GET /api/admin/deals/merchants` 下载人工确认或编辑过的商家，`POST /api/admin/deals/merchants` 上传 `merchants.json`（管理员 Bearer 认证，`multipart/form-data` 的 `file`，最大 1 MiB）。顶层为 `merchants` 数组，每个商家只包含以下可移植字段：

```json
{
  "merchants": [
    {
      "name": "示例云",
      "host": "example.com",
      "hosts": ["billing.example.com"],
      "affiliate": {
        "url": "https://example.com/aff/raw",
        "rule": "把推广参数加入商品直链，保留原套餐、地区和账期。"
      }
    }
  ]
}
```

- `host` 必填，用于按官网注册域匹配已有商家（同站子域视为同一商家）；已有商家的主域名保持不变，声明的主域名属于同站其他子域时记入附加域名。新商家 ID 继续按注册域自动生成，并标记为人工确认。
- `name`：新商家必填；已有商家省略时保留原名。`hosts`：省略时保留原附加域名，出现时整体替换，`[]` 清空。`affiliate`：省略时保留原规则，`null` 关闭 AFF，对象必须同时包含公开 HTTPS `url` 和不超过 4,000 字符的 `rule`。
- 导入是**新增或局部更新**，不删除未列出的商家，保留禁用状态、别名、论坛账号、商品参数、来源绑定和历史活动；只更新出现的字段。名称变化会同步活动和套餐展示名并推进修订号，提交后热更新索引。
- 文件内域名冲突、占用其他商家或来源授权域名、无效 AFF 规则会拒绝整份导入，不做部分写入。相同内容重复导入不写入、不推进版本也不增加审计。导出包含空 `hosts` 数组和 `affiliate: null`，可直接修改后回导。

### 可选：收信

在部署环境配置 `DEALS_IMAP_ADDR`（如 `imap.example.org:993`）、`DEALS_IMAP_USER`、`DEALS_IMAP_PASSWORD`（应用密码）、`DEALS_IMAP_FOLDER`（默认 `INBOX`）和 `DEALS_IMAP_AUTHSERV`（收件服务生成的第一条 `Authentication-Results` 中分号前的认证服务器 ID）。收件服务应覆盖伪造的同名认证头。在自定义清单的 `sources` 数组追加以下形式的来源，替换为确切的订阅发件地址：

```json
{"id":"vendor-newsletter","name":"商家订阅","kind":"email","senders":["newsletter@example.org"],"interval":"5m","workflow":"1. 只接受明确群发、公开且可重复使用的 VPS 促销，排除个人及一次性券。\n2. 核对原文、海报和截止日期，证据使用原始 email: 编号。\n3. 不访问个性化链接，无法判断公开性时跳过。"}
```

首次回看 7 天；按邮箱、目录、UIDVALIDITY 和 UID 断点续收。使用只读模式与 BODY.PEEK。只检查完整发件地址白名单、可信收件服务器的 DMARC 通过及发件域一致性。认证通过的主题、MIME 正文和图片直接交给 AI，不做关键词拦截或发布后二次筛选。AI 区分营销与事务邮件，排除个人、专属和一次性优惠，只摘录可公开的内容。邮件证据使用内部编号，公开页面不提供原件链接。

网关等待非流式响应超时时，可在部署 `.env` 设置 `DEALS_LLM_STREAM=1` 并重建 `llm`。仅改变 Deals 与模型之间的通信方式，需网关支持 OpenAI SSE 和 `stream_options.include_usage`；默认关闭。无论是否开启流式响应，任务提交均异步返回 HTTP 202。

### 模型思考强度

在「个人中心 → 优惠管理 → Agent 任务与执行时间线」选择思考强度并保存。管理员也可向 `POST /api/admin/deals` 发送 `{"action":"reasoning","key":"low"}`。可选 `none`、`minimal`、`low`、`medium`、`high`、`xhigh`、`max`，具体取决于模型支持。`none` 是显式关闭，`default` 则跟随 `DEALS_LLM_REASONING_EFFORT`；环境变量也为空时不发送该参数。

后台设置保存在 SQLite，导入来源不会覆盖。新建任务和手动重试读取当前设置，已入队的任务保留入队时的覆盖值。调整后台设置无需重启；修改部署默认值需要重建 `llm`。若长时间等待首个正文，可先尝试 `low`。

纯文本模型可设 `DEALS_EXTRACT_TEXT_ONLY=1`。不发送图片或浏览器截图。邮件有可读文字时仍交给模型判断；纯图片或其他仅有少量文字的海报保留重试。

### Deep Agent 配置

1. 保持 `DEALS_LLM_BASE_URL`、`DEALS_LLM_API_KEY`、`DEALS_LLM_MODEL` 使用同一私有模型。Compose 读取部署目录 `.env`，`DEALS_INTERNAL_TOKEN` 供 Go 和 Python 内网通信。
2. 在 `.env` 填写 `DEALS_FETCH_MCP_URL`、`DEALS_FETCH_MCP_TOKEN`、`DEALS_PLAYWRIGHT_MCP_URL`、`DEALS_PLAYWRIGHT_MCP_TOKEN`。使用 [ModelScope Fetch](https://www.modelscope.cn/mcp/servers/@modelcontextprotocol/fetch) 和 [Microsoft Playwright MCP](https://github.com/microsoft/playwright-mcp) **实例的连接地址**，不是详情页。默认读取 [独立配置模板](../../deploy/llm/deals-mcp.example.json)。若实例使用 SSE、不同认证头、无需令牌或自部署，复制为 `deploy/llm/deals-mcp.json`，设 `DEALS_MCP_FILE=./llm/deals-mcp.json`，修改 `transport`、`url`、`headers`；无认证时删除对应 `headers`。未填占位符的工具视作未配置。
3. 需要模型处理的来源内容均使用 Agent；官网等内容先由 Go 检测变化，未变化时不投递。升级时同时更新 Go 和 Python，保留任务目录及 SQLite。历史对照任务会被取消，不能发布；如需暂停某一来源，使用后台来源开关。
4. 在部署目录执行 `docker compose -f docker-compose.yml.server -f docker-compose.yml.dev up -d llm backend`。dev 连接线上 MCP，无需额外启动浏览器容器。进入「优惠管理 → Agent 任务与执行时间线 → 检查 MCP」检查认证和工具列表，再用单源预览验收实际页面。
5. Python 只启动一个服务进程，`DEALS_AGENT_CONCURRENCY=2` 控制进程内并发数。`./llm/data` 挂载到 `/app/data`，保存任务、事件、证据与 LangGraph SQLite 断点，不在多个进程间共享。最多排队 64 批，上新和复查轮流取任务，通道内按入队顺序执行。排队不计执行时限，Go 在投递和轮询时撤销整批失效的任务。单次 MCP 最多 45 秒，模型请求超时 150 秒。`DEALS_AGENT_TIMEOUT=600` 从首次执行开始计算，恢复不重置。后台区分 10 秒心跳、45 秒失联和 120 秒无进展，支持取消及仅重试未通过的条目。

`DEALS_AGENT_TOKENS=0` 暂时关闭单任务额度，`DEALS_DAILY_TOKENS` 单独生效。正数额度在每次推理开始前检查，执行中的调用可能超出阈值。升级时先更新执行器再设置 0，旧版会立即判超额。已有 Compose 显式写入 `120000` 时需同步改配置并重建 `llm`。管理页按类型和状态统计最近 100 批中已结束且有用量的任务，展示输入、输出合计及单批总量 P50、P95、最高值。基于网关返回的 usage 计数，不含未返回 usage 的消耗。

Agent 通过 LangChain MCP 适配器直接使用服务端的工具名、说明和参数。`page` 源在 Go 检测到首次或内容变化后才会创建 `discover` 任务，Agent 用原生 `fetch` 读取整页，截断时可用 `start_index` 续读。旧 Skill 如使用 `use_selector`、`browser` 或 `check_coupon`，请改用原生工具，见[示例清单](sources.example.json)。订阅及邮件保留增量发现，每批最多 10 条、邮件最多 5 封，按图片和字节限制拆分。复查按商家及来源组批。

发现、提取和复查分别加载对应指令，复查指令包含匿名试券流程。邮件提取不连接 MCP。连续 3 次或累计 6 次工具故障、连续 6 轮模型调用无新证据时，后续只允许提交 `BatchResult`。相同快照保留访问记录但不视为进展。SQLite 按访问顺序追加快照，首次启动时迁移旧内联记录，重启恢复计数与证据，ACK 后清理快照与断点。

从入口、商品、已登记商家和实际链接确定可访问的注册域，同一站点任意 HTTPS 路径、查询参数和子域均可访问。跨站从已观察到的链接扩展，无逐跳深度上限。Python 检查公网目标并从断点恢复站点范围；Go 按条目关联快照。`fetch` 和 `browser_navigate` 共享 `max_fetch`；其他浏览器操作每批另计 48 次，活动目录查询单独计数。升级时先更新 Python 执行器，避免旧版拒收超过 40 次的预算。

同一任务复用 Playwright MCP 会话。托管端的浏览器配置只能由一个会话使用，任务首次调用浏览器时申请，MCP 会话关闭后释放。等待时记录 `waiting_browser`，模型和 Fetch 可并发执行。模型可直接导航、点击、填表、选择、切换标签和读取快照，不按路径、控件文字或商城类型授权。托管端负责实际网络出口与浏览器运行环境。

管理接口 `GET /api/admin/deals/tasks` 返回最近 100 条任务；`GET /api/admin/deals/mcp-health` 探测 MCP；`POST /api/admin/deals` 可用 `{"action":"cancel","key":"任务 ID"}` 或 `retry`。只向管理员提供脱敏时间线，不返回原始模型输入和断点。

### 商品标识与匿名验券

- 商家档案 `product_params`：按优先级列出原商品链接中已存在的稳定商品参数，如 `["bundle","plan_id"]`。其后依次尝试常见商品参数（保留旧 `pid:` 标识）、有原文依据的 SKU、独立商品详情地址和套餐名。原套餐再次匹配时保留原业务键和已有商品标识，不重建价格历史。
- 模型根据 Skill、商品、地区、币种、账期和券码，自行决定是否匿名验券。无需来源开关、部署端主机清单或特定浏览器扩展。遇到登录即停，不提供个人资料、下单或支付。
- `review.verdict` 给出活动结论，`options` 和 `coupons` 按套餐 ID 报告库存、券码状态、前后金额。确认整场失效才结束活动；资格、门槛或登录限制不代表过期，售罄继续追踪。
- 后台「Agent 任务 → 时间线」展示逐套餐验券结果、可核实的前后实付、币种与账期。完整快照和断点仅在 Python 任务期间暂存，Go 对账后 ACK 清理。后台不展示购物车正文、会话或券码输入内容。

## 验收

单源预览使用内存 SQLite，默认只采集；官网和其他网页来源一样由 Go 抓取并生成变化候选。`-fixtures` 可为 RSS、论坛、Telegram 和官网指定 URL→正文样本，采集器不访问真实网络。官网候选交给远端 Agent 处理需要 `-agent`。

```sh
go run ./cmd/deals-preview -config docs/deals/sources.example.json -source racknerd-sale
go run ./cmd/deals-preview -config docs/deals/sources.example.json -source racknerd-sale -agent
go run ./cmd/deals-preview -config docs/deals/sources.example.json -source let-offers -fixtures docs/deals/fixtures/sources.json
go run ./cmd/deals-preview -config docs/deals/sources.example.json -source dmit-news -fixtures docs/deals/fixtures/dmit-news.json
go test ./test -run '^TestDeals'
```

`-agent` 通过 `DEALS_LLM_URL` 和 `DEALS_INTERNAL_TOKEN` 提交异步任务，等待结果并打印时间线，不和 `-fixtures` 混用。`fixtures/dmit-news.json` 模拟 RSS 与后续公告和商品页；`fixtures/sources.json` 包含其余十个来源的合成小样本。它们用于复现选择器、条目归并和模型行为，不代表当前在售价格。`-agent` 每次预览最多处理首批 12 条，`pending` 表示剩余或需重试的候选。

Python 测试按 `llm/tests/webssh/` 和 `llm/tests/deals/` 分组，在 `llm/` 下运行 `python -m pytest`。

用 NodeSeek、LET、五六家不同类型的官网和两三个官方频道试跑，再通过配置扩展到数十家商家。验收至少覆盖：

1. 一篇帖子里的多个套餐正确拆分，同一活动跨来源只展示一条，原文均可回查。
2. 首购价、续费价和付款周期准确展示；网友分享可见且核验状态清楚。
3. 重启补跑和重复执行不产生重复记录；单源失败不误下架。
4. AFF 转换能到达同一套餐并保留优惠码；非白名单商家和不匹配的链接使用原商品直链。
5. 桌面和手机上，优惠页的导航、间距、卡片和分页与现有页面一致。
6. 拆包后，WebSSH 的现有接口、SSE 和 API 池挂载通过回归。Deals 只使用自己的模型配置；私有 API 缺失或请求失败时，候选可重试，WebSSH 仍能正常工作。
7. 同帖被多个订阅收录或因回复、编辑再次出现时，只保留首次候选。重启不重复发布，已有活动按期复查。
