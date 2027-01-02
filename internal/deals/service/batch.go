package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"slices"
	"strconv"
	"time"

	"VPSBenchmarkBackend/internal/deals/model"
	"VPSBenchmarkBackend/internal/deals/store"
)

// agentItem 是任务内可独立核验、重试的一条输入。
type agentItem struct {
	ID        string          `json:"id"`                   // 候选键或活动编号
	Version   string          `json:"version"`              // 哈希或修订号
	Title     string          `json:"title"`                // 标题
	Document  *model.Document `json:"document,omitempty"`   // 采集的来源原文
	URLs      []string        `json:"urls,omitempty"`       // 可访问入口
	Options   []reviewOption  `json:"options,omitempty"`    // 复查报价
	FirstSeen *time.Time      `json:"first_seen,omitempty"` // 活动首次发现时间
	Single    bool            `json:"-"`                    // 参数异常的批次拆单定位，不改变模型输入
}

// agentBatch 发送任务上下文及本次上新适用的推广规则，不传递收件和 MCP 凭据。
type agentBatch struct {
	Preview         bool                           `json:"preview,omitempty"`          // 内存库预览不引用线上活动 ID
	Affiliates      map[string]model.AffiliateRule `json:"affiliates,omitempty"`       // 按商家注册域选择
	ReasoningEffort string                         `json:"reasoning_effort,omitempty"` // 当前批次的推理强度覆盖
	ID              string                         `json:"task_id"`                    // 幂等键
	Kind            string                         `json:"type"`                       // 任务类型
	Source          string                         `json:"source"`                     // 来源 ID
	Merchant        string                         `json:"merchant"`                   // 商家名称
	Workflow        string                         `json:"workflow"`                   // 来源 Skill
	Selector        string                         `json:"selector,omitempty"`         // 官网页面结构提示，不是原生 Fetch 参数
	Hosts           []string                       `json:"hosts"`                      // 已授权站点
	Email           bool                           `json:"email"`                      // 禁止外发邮件链接
	MaxFetch        int                            `json:"max_fetch"`                  // 页面预算
	AsOf            time.Time                      `json:"as_of"`                      // 核验时间
	Items           []agentItem                    `json:"items"`                      // 输入批次
}

var errBudget = errors.New("daily deals token budget exhausted")

/*
enqueue
@Description 生成稳定投递内容。每日额度不足时不占用候选。
@Create OpenCode 2026-12-12
@Param ctx context.Context 调度上下文
@Param batch agentBatch 同一来源的任务
@Param merchant string 商家标识
@Param parent string 重试前的任务标识
@Param actor int64 手动操作人
@Return err error 持久化错误
*/
func (p *Pipeline) enqueue(ctx context.Context, batch agentBatch, merchant, parent string, actor int64) error {
	// 每个拆分批次分别检查日预算；已入队任务仍可正常对账。
	limit, _ := strconv.Atoi(os.Getenv("DEALS_DAILY_TOKENS"))
	if limit > 0 && p.store.OverBudget(ctx, limit) {
		return errBudget
	}
	s := p.sourceByID[batch.Source]
	// 新任务和人工重试各生成独立 ID。网络重投走 syncOne，必须复用已保存的 ID 和请求体。
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return err
	}
	batch.ID = hex.EncodeToString(id)
	// 在入队时固定工作流、推理覆盖值和访问权限，避免同一 ID 重投时请求内容不同。
	batch.ReasoningEffort = p.reasoningEffort
	batch.Workflow = s.Workflow
	if s.Kind == "page" {
		batch.Selector = firstText(s.ItemSelector, s.ContentSelector)
	}
	batch.Email = s.Kind == "email"
	batch.Preview = p.Preview
	// 社区批次可能涉及多家，仅下发有推广配置的商家；复查同步下发当前商家的最新推广规则以便刷新旧活动推广链。
	batch.Affiliates = map[string]model.AffiliateRule{}
	for root, m := range p.byRoot {
		if m.Affiliate != nil && (merchant == "" || merchant == m.ID) {
			batch.Affiliates[root] = *m.Affiliate
		}
	}
	// 未设置时整批共享默认预算。显式较小的单条预算仍随合批累加，但不能超过执行器上限。
	batch.MaxFetch = pageBudget
	if s.MaxFetch > 0 {
		batch.MaxFetch = min(s.MaxFetch*len(batch.Items), pageBudget)
	}
	// TaskItem 只存可展示的进度和版本，完整文档仅随 Payload 投递。
	t := model.AgentTask{ID: batch.ID, Source: s.ID, Merchant: merchant, Version: p.versions[s.ID], Kind: batch.Kind, State: "pending", Parent: parent}
	for _, i := range batch.Items {
		t.Items = append(t.Items, model.TaskItem{ID: i.ID, Version: i.Version, Status: "pending"})
	}
	var err error
	t.Payload, err = json.Marshal(batch)
	if err != nil {
		return err
	}
	err = p.store.Enqueue(ctx, t, actor)
	// 占用冲突会回滚整批。定时器下轮重新选取空闲条目，手动重试则向管理员反馈冲突。
	if errors.Is(err, store.ErrClaimed) && actor == 0 {
		return nil
	}
	return err
}

/*
groupTasks
@Description 同来源、同商家组批，按输入大小、图片数量和条数拆分。
@Create OpenCode 2026-12-12
@Param ctx context.Context 调度上下文
@Param s Source 对应来源
@Param merchant string 商家标识
@Param batch agentBatch 待拆分的任务
@Param slots *int 当前调度通道剩余批次
@Return err error 入队错误
*/
func (p *Pipeline) groupTasks(ctx context.Context, s Source, merchant string, batch agentBatch, slots *int) error {
	batch.Source = s.ID
	// 复查已经解析过自动登记的商家。社区发现依靠原文链接，不下发全库域名。
	if batch.Hosts == nil {
		m := p.merchantByID[merchant]
		batch.Merchant, batch.Hosts = m.Name, append([]string{}, m.Hosts...)
	}
	// 每批只能共享一份来源工作流。邮件可能带有多张内联海报，条数上限更低。
	items := batch.Items
	limit := 10
	if s.Kind == "email" {
		limit = 5
	}
	for len(items) > 0 && *slots > 0 {
		n, size, images, options := 0, 0, 0, 0
		for _, i := range items {
			// 套餐数只决定能否合批。大活动整场独立投递，一次提交同一修订号的全部变更。
			options += len(i.Options)
			if n > 0 && (n >= limit || options > 100 || items[0].Single || i.Single) {
				break
			}
			raw, _ := json.Marshal(i)
			if i.Document != nil {
				images += len(i.Document.Images)
				// 内联图片单独按张数分批，不把 Base64 长度算作文本上下文。
				for _, image := range i.Document.Images {
					size -= len(image)
				}
			}
			size += len(raw)
			// 超限条目留给下一批。首条即使单独超出软限制也必须前进，避免拆批死循环。
			if n > 0 && (size > 100000 || images > 3) {
				break
			}
			n++
		}
		batch.Items, items = items[:n], items[n:]
		if err := p.enqueue(ctx, batch, merchant, "", 0); err != nil {
			return err
		}
		*slots--
	}
	return nil
}

/*
batchCandidates
@Description 将增量候选按来源拆成发现或提取任务，写入本地队列等待投递。
@Create OpenCode 2026-12-12
@Param ctx context.Context 调度上下文
@Param rows []model.Candidate 到期候选
@Param now time.Time 核验时间
@Return err error 入队错误
*/
func (p *Pipeline) batchCandidates(ctx context.Context, rows []model.Candidate, now time.Time) error {
	// 满载时不提前下载下一轮的图片。
	slots, err := p.store.TaskSlots(ctx, false)
	if err != nil || slots == 0 {
		return err
	}
	groups := map[string][]agentItem{}
	var order []string
	for _, c := range rows {
		s := p.sourceByID[c.SourceID]
		// 历史官网卡片由同一入口的整页任务覆盖，不能逐卡重复访问。
		if s.ID == "" || (s.Kind == "page" && c.ItemID != "discover") {
			if err := p.store.Publish(ctx, c, nil); err != nil {
				return err
			}
			continue
		}
		// 候选键用于占用，内容哈希用于结果校验。官网只发入口，其他来源随请求发送已采集原文。
		i := agentItem{ID: c.Key, Version: c.Hash, Title: limitText(c.Title, 900), Single: c.RetryMode == model.RetrySingle}
		if s.Kind == "page" {
			i.URLs = []string{s.URL}
		} else {
			d := c.Document
			if d.Links == nil {
				d.Links = []string{}
			}
			if !c.PublishedAt.IsZero() {
				d.PublishedAt = &c.PublishedAt
			}
			// 有正文的邮件无需等待外链图片加载。
			if len(d.Images) > 0 {
				p.images(ctx, s, &d)
				if len(d.Images) == 0 && d.Text == "" {
					if err := p.store.ScheduleRetry(ctx, c, now); err != nil {
						return err
					}
					continue
				}
			}
			i.Document = &d
		}
		if len(groups[s.ID]) == 0 {
			order = append(order, s.ID)
		}
		groups[s.ID] = append(groups[s.ID], i)
	}
	// 按来源分批，避免不同 Skill 和邮件输入混用。
	for _, id := range order {
		s := p.sourceByID[id]
		kind := "extract"
		if s.Kind == "page" {
			kind = "discover"
		}
		if err := p.groupTasks(ctx, s, s.Merchant, agentBatch{AsOf: now, Kind: kind, Items: groups[id]}, &slots); err != nil {
			return err
		}
	}
	return nil
}

/*
batchReviews
@Description 将同商家、同工作流的活动交给同一 Agent 共享证据。
@Create OpenCode 2026-12-12
@Param ctx context.Context 调度上下文
@Param rows []model.Campaign 到期活动
@Param now time.Time 核验时间
@Return err error 查询或入队错误
*/
func (p *Pipeline) batchReviews(ctx context.Context, rows []model.Campaign, now time.Time) error {
	if len(rows) == 0 {
		return nil
	}
	// Due 已完成过期、隐藏与停追；积压只影响新复查的投递。
	slots, err := p.store.TaskSlots(ctx, true)
	if err != nil || slots == 0 {
		return err
	}
	inputs, disabled, err := p.store.ReviewInputs(ctx, rows)
	if err != nil {
		return err
	}
	// 只复用仍启用的官网工作流，优先选择清单中的首个入口。
	enabled := maps.Clone(p.sourceByID)
	for _, id := range disabled {
		delete(enabled, id)
	}
	pages := map[string]Source{}
	for _, s := range p.feeds {
		if s.Kind == "page" && pages[s.Merchant].ID == "" && enabled[s.ID].ID != "" {
			pages[s.Merchant] = s
		}
	}
	groups := map[[2]string]agentBatch{}
	var order [][2]string
	for _, c := range rows {
		// 未经确认的商家只允许在自身登记域核验，不进入官方索引。
		input := inputs[c.ID]
		m := p.merchantByID[c.MerchantID]
		if v := input.Vendor; m.ID == "" && v.Host != "" {
			m = Merchant{ID: v.ID, Name: v.Name, Hosts: []string{v.Host}}
		}
		// 复查以活动为占用单位，套餐 ID 只用于精确关联价格、库存和验券结论。
		i := agentItem{ID: strconv.Itoa(int(c.ID)), Version: strconv.Itoa(int(c.Revision)), Title: c.Title, FirstSeen: &c.FirstSeen, Single: c.RetryMode == model.RetrySingle}
		// 优先将已保存的监控链接排入复查入口，供 Python 并发预抓取和模型直接核验。
		for _, checkURL := range c.CheckURLs {
			i.addReviewURL(checkURL)
		}
		src := i.reviewSource(enabled, pages[c.MerchantID], input.Evidence)
		if src.ID == "" || !i.reviewOptions(input.Options, m) {
			// 没有入口时不占用队列，也不刷新确认时间。
			if err := p.store.DelayReview(ctx, c, now, "no_entry"); err != nil {
				return err
			}
			continue
		}
		// 若活动已建立 CheckURLs 基准指纹且未超 AI 兜底周期，页面可见正文无变化时直接由代码续期，跳过 LLM。
		if canFingerprintBypass(c, input.Options, now) {
			if hash, ok := p.fetchFingerprint(ctx, c.CheckURLs); ok && hash == c.ReviewHash {
				if err := p.store.FingerprintRenewed(ctx, c, now); err != nil {
					return err
				}
				continue
			}
		}
		// 同一论坛可包含多个商家，复查还要按商家隔离授权域名。
		key := [2]string{src.ID, c.MerchantID}
		batch := groups[key]
		if len(batch.Items) == 0 {
			order = append(order, key)
			batch = agentBatch{AsOf: now, Kind: "review", Hosts: append([]string{}, m.Hosts...), Merchant: firstText(m.Name, c.Merchant)}
		}
		batch.Items = append(batch.Items, i)
		groups[key] = batch
	}
	for _, key := range order {
		if err := p.groupTasks(ctx, enabled[key[0]], key[1], groups[key], &slots); err != nil {
			return err
		}
	}
	return nil
}

/*
addReviewURL
@Description 按证据优先级收集网页和商品入口。
@Create OpenCode 2026-12-14
@Param raw string 历史入口或商品地址
*/
func (i *agentItem) addReviewURL(raw string) {
	if len(i.URLs) >= 16 || slices.Contains(i.URLs, raw) {
		return
	}
	if _, ok := publicURL(raw); ok {
		i.URLs = append(i.URLs, raw)
	}
}

/*
reviewSource
@Description 从启用的证据重建访问路径并选择复查工作流，禁止通过官网绕过停用的来源。
@Create OpenCode 2026-12-14
@Param enabled map[string]Source 当前启用的工作流
@Param page Source 同商家官网备用入口
@Param evidence []model.SourceEvidence 按时间倒序的历史证据
@Return src Source 选中的工作流，零值表示不可复查
*/
func (i *agentItem) reviewSource(enabled map[string]Source, page Source, evidence []model.SourceEvidence) Source {
	var src Source
	for _, e := range evidence {
		// 人工录入没有采集源，使用内部来源承载复查，仍须提供可核验入口。
		if e.SourceID == "" && e.Kind == "manual" {
			src = enabled[manualReview]
			i.addReviewURL(e.URL)
			continue
		}
		s, ok := enabled[e.SourceID]
		if !ok {
			continue
		}
		// 优先复用官网证据及原有下钻路径，避免仅凭社区转述确认有效。
		if src.ID == "" || e.Kind == "website" {
			src = s
		}
		i.addReviewURL(e.URL)
		for _, url := range e.Path {
			i.addReviewURL(url)
		}
	}
	if len(evidence) > 0 && src.ID == "" {
		return Source{}
	}
	if page.ID != "" && (src.Kind != "page" || len(i.URLs) == 0) {
		i.addReviewURL(page.URL)
		return page
	}
	return src
}

/*
reviewOptions
@Description 收集套餐和商品入口，只有商家域名时从官网首页开始。
@Create OpenCode 2026-12-14
@Param options []model.Offer 本活动的套餐
@Param m Merchant 复查商家
@Return ready bool 是否有可用入口
*/
func (i *agentItem) reviewOptions(options []model.Offer, m Merchant) bool {
	for _, o := range options {
		terms := o.Terms
		terms.PurchaseURL = DirectProductURL(terms.PurchaseURL)
		i.addReviewURL(terms.PurchaseURL)
		i.Options = append(i.Options, reviewOption{o.ID, terms, o.Availability})
	}
	if len(i.URLs) == 0 && len(m.Hosts) > 0 {
		i.addReviewURL("https://" + m.Hosts[0] + "/")
	}
	return len(i.URLs) > 0
}
