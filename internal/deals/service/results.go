package service

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"VPSBenchmarkBackend/internal/deals/model"
	"VPSBenchmarkBackend/internal/deals/store"
)

/*
itemEvidence
@Description 只允许从本条目入口实际可达的网页。不能将同批另一帖的证据用于当前候选。
@Create OpenCode 2026-12-12
@Param batch agentBatch 原始批次
@Param item agentItem 当前输入
@Param pages []model.Document 程序记录的实际访问
@Return docs []model.Document 经核验的证据
*/
func (p *Pipeline) itemEvidence(batch agentBatch, item agentItem, pages []model.Document) []model.Document {
	var docs []model.Document
	// 每个候选独立扩展可引用的注册域。同站各路径和子域共用入口，跨站从实际链接发现。
	roots := map[string]string{}
	observe := func(raw, parent string) {
		if u, ok := publicURL(raw); ok {
			root := model.SiteRoot(u.Hostname())
			if _, seen := roots[root]; !seen {
				roots[root] = parent
			}
		}
	}
	for _, raw := range item.URLs {
		observe(raw, "")
	}
	for _, host := range batch.Hosts {
		roots[model.SiteRoot(host)] = ""
	}
	if item.Document != nil {
		d := *item.Document
		docs = append(docs, d)
		if batch.Email {
			return docs
		}
		observe(d.URL, "")
		for _, link := range d.Links {
			observe(link, d.URL)
		}
	}
	for _, d := range pages {
		u, ok := publicURL(d.URL)
		if !ok || d.TaskID != "" && d.TaskID != batch.ID {
			continue
		}
		root := model.SiteRoot(u.Hostname())
		// 保留链接链用于重建下钻路径，但不再因域名未在初始链路中而丢弃实际抓取的公开页面。
		parent := roots[root]
		d.Parent = parent
		if d.URL != parent {
			roots[root] = d.URL
		}
		for _, link := range d.Links {
			observe(link, d.URL)
		}
		owner := p.byRoot[root].ID
		bound := p.sourceByID[batch.Source].Merchant
		d.Official = owner != "" && (bound == "" || owner == bound)
		docs = append(docs, d)
	}
	return docs
}

/*
currentCampaign
@Description 人工重试和结果落库共用商家、终态及修订号检查。
@Create OpenCode 2026-12-14
@Param c model.Campaign 最新活动
@Param merchant string 任务商家
@Return ok bool 任务是否仍有效
*/
func (item agentItem) currentCampaign(c model.Campaign, merchant string) bool {
	return c.ID != 0 && !c.Terminal() && c.MerchantID == merchant && strconv.Itoa(int(c.Revision)) == item.Version
}

/*
currentCandidate
@Description 只允许处理仍属本来源、版本相同且尚未消费的候选。
@Create OpenCode 2026-12-14
@Param c model.Candidate 当前候选
@Param source string 任务来源
@Return ok bool 是否仍可处理
*/
func (item agentItem) currentCandidate(c model.Candidate, source string) bool {
	return c.SourceID == source && c.Hash == item.Version && c.ProcessedHash != c.Hash
}

// batchApplication 只在一次终态事务内使用，复查和上新共享同一批证据与写入连接。
type batchApplication struct {
	db            *store.Store     // SyncTask 的事务连接
	task          *model.AgentTask // 待提交的本地任务及逐项摘要
	batch         agentBatch       // 原始授权和输入顺序
	pages         []model.Document // 通过任务级校验的证据
	failedTool    bool             // 存在不可恢复的硬故障时不能将漏读视为无优惠
	transientTool bool             // 存在瞬时工具故障时复查走短退避
	now           time.Time        // 本轮提交时间
	catalog       map[string]uint  // 实际检索过的商家和查询时的活动水位
	initialLatest map[string]uint  // 本批写入前各商家的初始活动水位，避免同批前一条写入误杀后一条
	hashIDs       []uint           // 事务提交后需刷新基准指纹的活动 ID
	hashKeys      []string         // 事务提交后需刷新基准指纹的活动业务键
}

/*
isHardToolFailure
@Description 区分不可恢复的硬故障与可降级到浏览器的软拦截，避免单次 fetch 受限连坐整批跳过项。
@Param e model.AgentEvent 任务事件
@Return hard bool 是否为硬故障
*/
func isHardToolFailure(e model.AgentEvent) bool {
	if e.Step != "tool_failed" {
		return false
	}
	switch e.Error {
	case "robots_disallowed", "http_401", "http_403", "http_404", "http_409", "fetch_short_circuit":
		return false
	default:
		return true
	}
}

/*
isTransientToolFailure
@Description 仅对不可恢复且非确定性的工具故障走短退避，避免复查高频空转。
@Param e model.AgentEvent 任务事件
@Return transient bool 是否属于瞬时工具故障
*/
func isTransientToolFailure(e model.AgentEvent) bool {
	return isHardToolFailure(e)
}

/*
applyBatch
@Description 按输入逐条对账，缺项、重项及无证据的结果不消费候选。仅保留失败项供重试。
@Create OpenCode 2026-12-12
@Param ctx context.Context 对账上下文
@Param db *store.Store 当前事务
@Param task *model.AgentTask 待更新的任务
@Param out batchOutput 返回数据
@Param now time.Time 本地提交时间
@Return hashIDs []uint 需刷新基准指纹的活动 ID
@Return hashKeys []string 需刷新基准指纹的活动业务键
@Return err error 业务写入错误
*/
func (p *Pipeline) applyBatch(ctx context.Context, db *store.Store, task *model.AgentTask, out batchOutput, now time.Time) ([]uint, []string, error) {
	// 以持久化的输入为准遍历，不能按模型返回的顺序、条数或自报版本更新业务数据。
	// db 属于 SyncTask 的事务。业务错误返回给外层回滚；证据不足只让对应条目重试。
	var batch agentBatch
	if err := json.Unmarshal(task.Payload, &batch); err != nil {
		return nil, nil, err
	}
	if len(task.Items) != len(batch.Items) || batch.ID != task.ID || batch.Source != task.Source || batch.Kind != task.Kind {
		return nil, nil, errors.New("mismatched batch")
	}
	a := batchApplication{
		db: db, task: task, batch: batch, now: now, pages: out.Documents, catalog: out.Catalog,
		failedTool:    slices.ContainsFunc(task.Events, isHardToolFailure),
		transientTool: slices.ContainsFunc(task.Events, isTransientToolFailure),
		initialLatest: map[string]uint{},
	}
	// 每个输入必须恰好匹配一条回答，重复 ID 和漏答均不采信。
	answers := make(map[string]decision, len(out.Results))
	for _, d := range out.Results {
		if _, seen := answers[d.ID]; seen {
			answers[d.ID] = decision{}
		} else {
			answers[d.ID] = d
		}
	}
	var retry []agentItem
	for n, item := range batch.Items {
		// 默认保留待重试，只有明确通过校验、确认跳过或版本过期时才改写。
		info := &task.Items[n]
		info.Status = "retry"
		var err error
		if batch.Kind == "review" {
			err = p.applyReview(ctx, &a, n, answers[item.ID])
		} else {
			err = p.applyCandidate(ctx, &a, n, answers[item.ID])
		}
		if err != nil {
			return nil, nil, err
		}
		// 即使执行器返回 succeeded，Go 仍可能因证据不完整将本地状态降为 partial。
		if info.Status == "retry" || info.Status == model.RetryBlocked {
			retry = append(retry, item)
			if task.State == "succeeded" {
				task.State = "partial"
			}
		}
	}
	// 原任务保留所有条目的处理摘要，但人工重试只能重投未完成项，不能重复发布成功项。
	task.Payload = nil
	if len(retry) > 0 {
		batch.Items = retry
		payload, err := json.Marshal(batch)
		if err != nil {
			return nil, nil, err
		}
		task.Payload = payload
	}
	return a.hashIDs, a.hashKeys, nil
}

/*
retryMode
@Description 参数错误先拆单隔离，单项确定无效时暂停自动重投，保留人工重试入口。
@Create OpenCode 2026-12-15
@Param info *model.TaskItem 本条任务摘要
@Return mode string 自动重试方式
*/
func (a *batchApplication) retryMode(info *model.TaskItem) string {
	if !strings.HasPrefix(a.task.Error, "invalid task") && !strings.HasPrefix(a.task.Error, "model_invalid:") {
		return ""
	}
	// 不能因为一个异常输入暂停同批所有活动。
	if len(a.batch.Items) > 1 {
		info.Summary = model.RetrySingle
		return model.RetrySingle
	}
	info.Status, info.Summary = model.RetryBlocked, model.RetryBlocked
	return model.RetryBlocked
}

/*
applyReview
@Description 按修订号校验复查结果；核验不足只安排退避，不能延长活动寿命。
@Create OpenCode 2026-12-14
@Param ctx context.Context 对账上下文
@Param a *batchApplication 本次事务和批次
@Param n int 原始输入序号
@Param d decision 唯一回答，缺项或重复时为零值
@Return err error 数据库错误
*/
func (p *Pipeline) applyReview(ctx context.Context, a *batchApplication, n int, d decision) error {
	item, info := a.batch.Items[n], &a.task.Items[n]
	c, err := a.db.Campaign(ctx, item.ID)
	if err != nil {
		return err
	}
	if !item.currentCampaign(c, a.task.Merchant) {
		info.Status = "stale"
		return nil
	}
	// 活动修订未变，直接应用 AI 的结构化结论，不再用页面语言或关键词二次判定。
	if d.Status == "accepted" {
		r, summaries := reviewResult(item, p.merchantByID[a.task.Merchant], p.communityHosts(), d.Review)
		info.Coupons = summaries
		if r.Verdict != "unknown" {
			info.Status, info.Summary = "applied", r.Verdict
			a.recordEvidence(info, r.URL)
			if r.Verdict != "invalid" && (len(r.CheckURLs) > 0 || len(c.CheckURLs) > 0) {
				a.hashIDs = append(a.hashIDs, c.ID)
			}
			return a.db.Reviewed(ctx, c, r, a.now)
		}
	}
	switch {
	case a.task.Error == "BudgetExceeded":
		info.Summary = "budget"
	case a.task.State == "timed_out" || a.task.State == "failed" || (a.transientTool && d.Status != "accepted"):
		info.Summary = "transient"
	default:
		info.Summary = "unknown"
	}
	reason := info.Summary
	c.RetryMode = a.retryMode(info)
	return a.db.DelayReview(ctx, c, a.now, reason)
}

/*
applyCandidate
@Description 只消费仍属当前来源和版本、且有可信报价或可确认跳过的候选。
@Create OpenCode 2026-12-14
@Param ctx context.Context 对账上下文
@Param a *batchApplication 本次事务和批次
@Param n int 原始输入序号
@Param d decision 唯一回答，缺项或重复时为零值
@Return err error 数据库错误
*/
func (p *Pipeline) applyCandidate(ctx context.Context, a *batchApplication, n int, d decision) error {
	item, info := a.batch.Items[n], &a.task.Items[n]
	c, err := a.db.GetCandidate(ctx, item.ID)
	if err != nil {
		return err
	}
	if !item.currentCandidate(c, a.batch.Source) {
		info.Status = "stale"
		return nil
	}
	// 没读到证据或工具故障时，不能把“读不到”当作“没有优惠”。
	switch d.Status {
	case "skipped":
		docs := p.itemEvidence(a.batch, item, a.pages)
		if len(docs) > 0 && !a.failedTool {
			info.Status = "skipped"
			return a.db.Publish(ctx, c, nil)
		}
		if len(docs) == 0 {
			info.Summary = "no_evidence"
		} else {
			info.Summary = "tool_failed"
		}
	case "accepted":
		docs := p.itemEvidence(a.batch, item, a.pages)
		// 先校验整个候选的快照，同一活动有多条明细时不能逐条比较递增的修订号。
		ok, err := a.bindReferences(ctx, d.Offers)
		if err != nil {
			return err
		}
		if !ok {
			info.Summary = "ref_mismatch"
			break
		}
		offers := p.batchOffers(p.sourceByID[a.batch.Source], c, docs, d.Offers, a.batch.AsOf)
		if len(offers) == 0 {
			info.Summary = "evidence_mismatch"
			break
		}
		if ok, err := p.catalogCurrent(ctx, a, offers); err != nil {
			return err
		} else if !ok {
			info.Summary = "catalog_stale"
			break
		}
		info.Status, info.Count, info.Summary = "applied", 0, offers[0].Title
		for _, offer := range offers {
			if !offer.Unchanged {
				info.Count++
			}
			if len(offer.CheckURLs) > 0 && !slices.Contains(a.hashKeys, offer.CampaignKey) {
				a.hashKeys = append(a.hashKeys, offer.CampaignKey)
			}
			a.recordEvidence(info, offer.Evidence.URL)
		}
		if info.Count == 0 {
			info.Status, info.Summary = "skipped", "已有活动，仅更新来源证据"
		}
		return a.db.Publish(ctx, c, offers)
	default:
		info.Summary = firstText(limitText(d.Reason, 160), d.Status, "missing_decision")
	}
	c.RetryMode = a.retryMode(info)
	return a.db.ScheduleRetry(ctx, c, a.now)
}

/*
recordEvidence
@Description 管理摘要只记录核验过的域名或邮件标志，不展示购物车参数、邮件地址或正文。
@Create OpenCode 2026-12-14
@Param info *model.TaskItem 条目摘要
@Param raw string 证据定位符
*/
func (a *batchApplication) recordEvidence(info *model.TaskItem, raw string) {
	host := "email"
	if u, ok := publicURL(raw); ok {
		host = u.Hostname()
	} else if !a.batch.Email {
		return
	}
	if !slices.Contains(info.Evidence, host) {
		info.Evidence = append(info.Evidence, host)
	}
}

/*
batchOffers
@Description 对同一 URL 的多个分段或截图分别验证，并重建下钻路径。
@Create OpenCode 2026-12-12
@Param s Source 采集来源
@Param c model.Candidate 原始候选
@Param docs []model.Document 本条可引用的证据
@Param drafts []extractedOffer 模型报价
@Param at time.Time 观察时间
@Return offers []model.OfferWithEvidence 可提交的报价
*/
func (p *Pipeline) batchOffers(s Source, c model.Candidate, docs []model.Document, drafts []extractedOffer, at time.Time) []model.OfferWithEvidence {
	// 收集本批实际抓取到的公开页面主机，供社区来源归属商家时使用。
	observed := make([]string, 0, len(docs))
	for _, doc := range docs {
		if u, ok := publicURL(doc.URL); ok {
			observed = append(observed, u.Hostname())
		}
	}
	// 同一 URL 可能对应多个分页片段或截图。每份报价必须由其中一份文档独立支持。
	var offers []model.OfferWithEvidence
	for _, draft := range drafts {
		for i, d := range docs {
			if s.Kind != "email" && (!sameEvidenceURL(d.URL, draft.EvidenceURL) || draft.EvidenceID != "" && draft.EvidenceID != d.ID) {
				continue
			}
			// 沿访问记录向前追溯父页面，再翻转为从入口到证据的展示顺序。
			var path []string
			parent := d.Parent
			for j := i - 1; j >= 0 && parent != ""; j-- {
				if docs[j].URL == parent {
					path = append(path, parent)
					parent = docs[j].Parent
				}
			}
			slices.Reverse(path)
			o := p.acceptOffer(s, c, d, path, observed, draft, at)
			if o == nil {
				continue
			}
			if draft.target != nil && draft.target.MerchantID != o.Record.MerchantID {
				return nil
			}
			o.Evidence.Path = path
			// 官网报价提供校验证据，同时保留引导到官网的原始社区帖或频道消息。
			if d.URL != c.Document.URL && !c.Document.Official && s.Kind != "email" && canonicalURL(c.Document.URL) != "" {
				_, kind := p.identifyMerchant(s, c.Author, c.Document, o.Record.Merchant)
				o.Additional = append(o.Additional, model.SourceEvidence{
					Key: hashText(kind, canonicalURL(c.Document.URL), ""), SourceID: s.ID, Kind: kind,
					Name: s.Name, URL: c.Document.URL, Author: c.Author, SeenAt: c.CollectedAt, DocumentHash: hashDocument(c.Document, ""),
				})
			}
			offers = append(offers, *o)
			break
		}
	}
	return offers
}
