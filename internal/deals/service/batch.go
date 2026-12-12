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
	"strings"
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
	ID       string      `json:"task_id"`            // 幂等键
	Kind     string      `json:"type"`               // 任务类型
	Source   string      `json:"source"`             // 来源 ID
	Merchant string      `json:"merchant"`           // 商家名称
	Workflow string      `json:"workflow"`           // 来源 Skill
	Selector string      `json:"selector,omitempty"` // 可选的原始 HTML 条目选择器
	Hosts    []string    `json:"hosts"`              // 已授权站点
	Browser  bool        `json:"browser"`            // 允许浏览器
	Email    bool        `json:"email"`              // 禁止外发邮件链接
	MaxFetch int         `json:"max_fetch"`          // 页面预算
	AsOf     time.Time   `json:"as_of"`              // 核验时间
	Items    []agentItem `json:"items"`              // 输入批次
}

/*
agentMode
@Description 按来源选择发布权，正式接管优先于对照。
@Create OpenCode 2026-12-12
@Param id string 来源 ID
@Return mode string live、shadow 或空
*/
func agentMode(id string) string {
	for _, mode := range []string{"AGENT", "SHADOW"} {
		for _, v := range strings.Split(os.Getenv("DEALS_"+mode+"_SOURCES"), ",") {
			v = strings.TrimSpace(v)
			if id != "" && (v == id || v == "*") {
				if mode == "AGENT" {
					return "live"
				}
				return "shadow"
			}
		}
	}
	return ""
}

/*
taskVersion
@Description 来源或商家授权变化时拒绝旧任务结果。
@Create OpenCode 2026-12-12
@Param s Source 本次来源
@Return version string 配置摘要
*/
func (p *Pipeline) taskVersion(s Source) string {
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
	limit, _ := strconv.Atoi(os.Getenv("DEALS_DAILY_TOKENS"))
	if limit > 0 && p.store.OverBudget(ctx, limit) {
		return errBudget
	}
	s := p.sourceByID[batch.Source]
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return err
	}
	batch.ID = hex.EncodeToString(id)
	batch.Workflow = s.Workflow
	if s.Kind == "page" {
		batch.Selector = s.ItemSelector
	}
	batch.Email = s.Kind == "email"
	batch.Browser = s.Browser
	batch.MaxFetch = s.MaxFetch
	if batch.MaxFetch == 0 {
		batch.MaxFetch = 4
	}
	batch.MaxFetch *= len(batch.Items)
	t := model.AgentTask{ID: batch.ID, Source: s.ID, Merchant: merchant, Version: p.taskVersion(s), Kind: batch.Kind, State: "pending", Shadow: agentMode(s.ID) == "shadow", Parent: parent}
	for _, i := range batch.Items {
		t.Items = append(t.Items, model.TaskItem{ID: i.ID, Version: i.Version, Status: "pending"})
	}
	var err error
	t.Payload, err = json.Marshal(batch)
	if err != nil {
		return err
	}
	err = p.store.Enqueue(ctx, t, actor)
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
	batch.Source = s.ID
	m := p.merchantByID[merchant]
	batch.Merchant = m.Name
	batch.Hosts = append([]string{}, m.Hosts...)
	if len(batch.Hosts) == 0 {
		vendors, err := p.store.Vendors(ctx)
		if err != nil {
			return err
		}
		for _, v := range vendors {
			if !v.Disabled && (merchant == "" || v.ID == merchant) {
				batch.Hosts = append(batch.Hosts, v.Host)
				if merchant != "" {
					batch.Merchant = v.Name
				}
			}
		}
		if merchant == "" {
			for host, owner := range p.merchantHost {
				if !p.store.Disabled(ctx, owner.ID) {
					batch.Hosts = append(batch.Hosts, host)
				}
			}
		}
	}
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
@Description 提交增量候选，返回仍由旧链路发布的候选。
@Create OpenCode 2026-12-12
@Param ctx context.Context 调度上下文
@Param rows []model.Candidate 到期候选
@Param now time.Time 核验时间
@Return legacy []model.Candidate 旧链路候选
@Return err error 入队错误
*/
func (p *Pipeline) batchCandidates(ctx context.Context, rows []model.Candidate, now time.Time) ([]model.Candidate, error) {
	var legacy []model.Candidate
	groups := map[string][]agentItem{}
	for _, c := range rows {
		s := p.sourceByID[c.SourceID]
		mode := agentMode(s.ID)
		if mode != "live" {
			if c.ItemID == "discover" && s.Kind == "page" {
				if err := p.store.Publish(ctx, c, nil); err != nil {
					return nil, err
				}
				continue
			}
			legacy = append(legacy, c)
		}
		if mode == "" {
			continue
		}
		i := agentItem{ID: c.Key, Version: c.Hash, Title: limitText(c.Title, 900)}
		if s.Kind == "page" {
			i.URLs = []string{s.URL}
			if len(groups[s.ID]) > 0 {
				if mode == "live" && c.ItemID != "discover" {
					if err := p.store.Publish(ctx, c, nil); err != nil {
						return nil, err
					}
				}
				continue
			}
		} else {
			d := c.Document
			if d.Links == nil {
				d.Links = []string{}
			}
			if !c.PublishedAt.IsZero() {
				d.PublishedAt = &c.PublishedAt
			}
			if len(d.Images) > 0 {
				p.images(ctx, s, &d)
				if len(d.Images) == 0 && (len(d.Text) < 20 || s.Kind == "email") {
					if mode == "live" {
						if err := p.store.ScheduleRetry(ctx, c, now.Add(15*time.Minute)); err != nil {
							return nil, err
						}
					}
					continue
				}
			}
			i.Document = &d
		}
		groups[s.ID] = append(groups[s.ID], i)
	}
	for id, items := range groups {
		s := p.sourceByID[id]
		kind := "extract"
		if s.Kind == "page" {
			kind = "discover"
		}
		if err := p.groupTasks(ctx, s, s.Merchant, agentBatch{AsOf: now, Kind: kind, Items: items}); err != nil {
			return nil, err
		}
	}
	return legacy, nil
}

/*
batchReviews
@Description 将同商家、同工作流的活动交给同一 Agent 共享证据。
@Create OpenCode 2026-12-12
@Param ctx context.Context 调度上下文
@Param rows []model.Campaign 到期活动
@Param now time.Time 核验时间
@Return legacy []model.Campaign 旧链路活动
@Return err error 查询或入队错误
*/
func (p *Pipeline) batchReviews(ctx context.Context, rows []model.Campaign, now time.Time) ([]model.Campaign, error) {
	if os.Getenv("DEALS_AGENT_SOURCES") == "" && os.Getenv("DEALS_SHADOW_SOURCES") == "" {
		return rows, nil
	}
	var legacy []model.Campaign
	groups := map[[2]string][]agentItem{}
	for _, c := range rows {
		opts, err := p.store.Options(ctx, []uint{c.ID})
		if err != nil {
			return nil, err
		}
		var ids []uint
		i := agentItem{ID: strconv.Itoa(int(c.ID)), Version: strconv.Itoa(int(c.Revision)), Title: c.Title, FirstSeen: &c.FirstSeen}
		add := func(raw string) {
			if u, ok := publicURL(raw); ok && verificationPage(u) && len(i.URLs) < 16 && !slices.Contains(i.URLs, raw) {
				i.URLs = append(i.URLs, raw)
			}
		}
		for _, o := range opts {
			ids = append(ids, o.ID)
			i.Options = append(i.Options, reviewOption{o.ID, o.Terms, o.Availability})
		}
		ev, err := p.store.ListEvidence(ctx, ids)
		if err != nil {
			return nil, err
		}
		var src Source
		enabled := len(ev) == 0
		for _, e := range ev {
			if e.SourceID == "" && e.Kind == "manual" {
				enabled = true
				add(e.URL)
				continue
			}
			s, ok := p.sourceByID[e.SourceID]
			if !ok {
				continue
			}
			state, err := p.store.GetSourceProgress(ctx, s.ID)
			if err != nil {
				return nil, err
			}
			if state.Disabled {
				continue
			}
			enabled = true
			if src.ID == "" || e.Kind == "website" {
				src = s
			}
			if e.Kind == "website" {
				add(e.URL)
				for _, url := range e.Path {
					add(url)
				}
			}
		}
		// 不能用同商家其他页面绕过所有原始来源的停用或移除。
		if !enabled {
			legacy = append(legacy, c)
			continue
		}
		if src.ID == "" || !src.Browser {
			for _, s := range p.settings.Sources {
				if s.Merchant == c.MerchantID && s.Kind == "page" && agentMode(s.ID) != "" {
					state, err := p.store.GetSourceProgress(ctx, s.ID)
					if err != nil {
						return nil, err
					}
					if !state.Disabled {
						src = s
						add(s.URL)
						break
					}
				}
			}
		}
		mode := agentMode(src.ID)
		if mode != "live" {
			legacy = append(legacy, c)
		}
		if mode != "" {
			// 优先保留活动页和原始证据路径，避免套餐链接耗尽入口上限。
			for _, o := range opts {
				add(o.Terms.PurchaseURL)
			}
			key := [2]string{src.ID, c.MerchantID}
			groups[key] = append(groups[key], i)
		}
	}
	for key, items := range groups {
		if err := p.groupTasks(ctx, p.sourceByID[key[0]], key[1], agentBatch{AsOf: now, Kind: "review", Items: items}); err != nil {
			return nil, err
		}
	}
	return legacy, nil
}
