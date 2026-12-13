package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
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
	Document  *model.Document `json:"document,omitempty"`   // 已脱敏原文
	URLs      []string        `json:"urls,omitempty"`       // 可访问入口
	Options   []reviewOption  `json:"options,omitempty"`    // 复查报价
	FirstSeen *time.Time      `json:"first_seen,omitempty"` // 活动首次发现时间
}

// agentBatch 仅发送模型所需的来源配置，不传递发件人、AFF 规则或 MCP 凭据。
type agentBatch struct {
	ReasoningEffort string      `json:"reasoning_effort,omitempty"` // 当前批次的推理强度覆盖
	ID              string      `json:"task_id"`                    // 幂等键
	Kind            string      `json:"type"`                       // 任务类型
	Source          string      `json:"source"`                     // 来源 ID
	Merchant        string      `json:"merchant"`                   // 商家名称
	Workflow        string      `json:"workflow"`                   // 来源 Skill
	Selector        string      `json:"selector,omitempty"`         // 官网页面结构提示，不是原生 Fetch 参数
	Hosts           []string    `json:"hosts"`                      // 已授权站点
	Browser         bool        `json:"browser"`                    // 允许浏览器
	Cart            bool        `json:"cart,omitempty"`             // 仅在授权商家的活动复查中开启
	Email           bool        `json:"email"`                      // 禁止外发邮件链接
	MaxFetch        int         `json:"max_fetch"`                  // 页面预算
	AsOf            time.Time   `json:"as_of"`                      // 核验时间
	Items           []agentItem `json:"items"`                      // 输入批次
}

var errBudget = errors.New("daily deals token budget exhausted")

/*
taskVersion
@Description 来源或商家授权变化时拒绝旧任务结果。
@Create OpenCode 2026-12-12
@Param s Source 本次来源
@Return version string 配置摘要
*/
func (p *Pipeline) taskVersion(s Source) string {
	// 社区帖可能引用任意已登记商家，专页名称也会改变活动归属，因此指纹不只包含当前来源。
	data, _ := json.Marshal([]any{s, p.settings.Merchants, p.campaignNames})
	return hashText(string(data))[:16]
}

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
	batch.Browser = s.Browser
	batch.Cart = batch.Kind == "review" && s.Cart && s.Browser && merchant != "" && merchant == s.Merchant
	batch.MaxFetch = s.MaxFetch
	if batch.MaxFetch == 0 {
		batch.MaxFetch = 4
	}
	// 来源配置是单条预算，交给 Agent 的是同批条目共享的总额。
	batch.MaxFetch *= len(batch.Items)
	// TaskItem 只存可展示的进度和版本，完整文档仅随 Payload 投递。
	t := model.AgentTask{ID: batch.ID, Source: s.ID, Merchant: merchant, Version: p.taskVersion(s), Kind: batch.Kind, State: "pending", Parent: parent}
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
@Return err error 入队错误
*/
func (p *Pipeline) groupTasks(ctx context.Context, s Source, merchant string, batch agentBatch) error {
	// Hosts 只限制复查结论和购物车权限。社区发现依靠原文的精确链接，不下发全库域名。
	batch.Source = s.ID
	m := p.merchantByID[merchant]
	batch.Merchant = m.Name
	batch.Hosts = append([]string{}, m.Hosts...)
	if merchant != "" && len(batch.Hosts) == 0 {
		v, err := p.store.Vendor(ctx, merchant)
		if err != nil {
			return err
		}
		if v.ID != "" && !v.Disabled {
			batch.Hosts = append(batch.Hosts, v.Host)
			batch.Merchant = v.Name
		}
	}
	// 每批只能共享一份来源工作流。邮件可能带有多张内联海报，条数上限更低。
	items := batch.Items
	limit := 10
	if s.Kind == "email" {
		limit = 5
	}
	for len(items) > 0 {
		n, size, images := 0, 0, 0
		for _, i := range items {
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
			if n > 0 && (n >= limit || size > 100000 || images > 3) {
				break
			}
			n++
		}
		batch.Items, items = items[:n], items[n:]
		if err := p.enqueue(ctx, batch, merchant, "", 0); err != nil {
			return err
		}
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
	groups := map[string][]agentItem{}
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
		i := agentItem{ID: c.Key, Version: c.Hash, Title: limitText(c.Title, 900)}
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
			// 图片下载失败时，短文或邮件可能失去唯一报价证据，保留候选等下一轮重试。
			if len(d.Images) > 0 {
				p.images(ctx, s, &d)
				if len(d.Images) == 0 && (len(d.Text) < 20 || s.Kind == "email") {
					if err := p.store.ScheduleRetry(ctx, c, now.Add(15*time.Minute)); err != nil {
						return err
					}
					continue
				}
			}
			i.Document = &d
		}
		groups[s.ID] = append(groups[s.ID], i)
	}
	// 按来源分批，避免不同 Skill、浏览器权限和邮件隐私规则混用。
	for id, items := range groups {
		s := p.sourceByID[id]
		kind := "extract"
		if s.Kind == "page" {
			kind = "discover"
		}
		if err := p.groupTasks(ctx, s, s.Merchant, agentBatch{AsOf: now, Kind: kind, Items: items}); err != nil {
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
	groups := map[[2]string][]agentItem{}
	for _, c := range rows {
		opts, err := p.store.Options(ctx, []uint{c.ID})
		if err != nil {
			return err
		}
		// 复查以活动为占用单位，套餐 ID 只用于精确关联价格、库存和验券结论。
		var ids []uint
		i := agentItem{ID: strconv.Itoa(int(c.ID)), Version: strconv.Itoa(int(c.Revision)), Title: c.Title, FirstSeen: &c.FirstSeen}
		// 只把可公开核验的地址加入普通入口，购物车直链随套餐传递，单独授权。
		add := func(raw string) {
			if u, ok := publicURL(raw); ok && verificationPage(u) && len(i.URLs) < 16 && !slices.Contains(i.URLs, raw) {
				i.URLs = append(i.URLs, raw)
			}
		}
		for _, o := range opts {
			ids = append(ids, o.ID)
			// 复查始终使用原商家的商品地址，不跟随任何站内推广参数。
			terms := o.Terms
			terms.PurchaseURL = p.merchantByID[c.MerchantID].directProduct(terms.PurchaseURL)
			i.Options = append(i.Options, reviewOption{o.ID, terms, o.Availability})
		}
		ev, err := p.store.ListEvidence(ctx, ids)
		if err != nil {
			return err
		}
		// 从历史证据反查仍启用的工作流。没有证据和证据全部停用是两种不同情况。
		var src Source
		enabled := len(ev) == 0
		for _, e := range ev {
			// 人工录入没有采集源，使用内部来源承载复查，仍须提供可核验入口。
			if e.SourceID == "" && e.Kind == "manual" {
				enabled = true
				src = p.sourceByID[manualReview]
				add(e.URL)
				continue
			}
			s, ok := p.sourceByID[e.SourceID]
			if !ok {
				continue
			}
			state, err := p.store.GetSourceProgress(ctx, s.ID)
			if err != nil {
				return err
			}
			if state.Disabled {
				continue
			}
			enabled = true
			// 优先复用官网证据及原有下钻路径，避免仅凭社区转述确认有效。
			if src.ID == "" || e.Kind == "website" {
				src = s
			}
			if e.Kind == "website" || e.Kind == "community" && len(e.Path) > 0 {
				add(e.URL)
				for _, url := range e.Path {
					add(url)
				}
			}
		}
		// 不能用同商家其他页面绕过所有原始来源的停用或移除。
		if enabled && !src.Browser {
			for _, s := range p.settings.Sources {
				if s.Merchant == c.MerchantID && s.Kind == "page" {
					state, err := p.store.GetSourceProgress(ctx, s.ID)
					if err != nil {
						return err
					}
					if !state.Disabled {
						src = s
						add(s.URL)
						break
					}
				}
			}
		}
		// 找不到合法来源时只推迟调度，不刷新活动的最后确认时间。
		if src.ID == "" || (src.ID == manualReview && len(i.URLs) == 0) {
			if err := p.store.DelayReview(ctx, c, now.Add(p.store.Recheck)); err != nil {
				return err
			}
			continue
		}
		// 优先保留活动页和原始证据路径，避免套餐链接耗尽入口上限。
		for _, o := range i.Options {
			add(o.PurchaseURL)
		}
		// 一个论坛可包含多个商家，复查还要按商家隔离授权域名和套餐上下文。
		key := [2]string{src.ID, c.MerchantID}
		groups[key] = append(groups[key], i)
	}
	for key, items := range groups {
		if err := p.groupTasks(ctx, p.sourceByID[key[0]], key[1], agentBatch{AsOf: now, Kind: "review", Items: items}); err != nil {
			return err
		}
	}
	return nil
}
