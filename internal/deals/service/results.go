package service

import (
	"context"
	"encoding/json"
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
@Return carts map[string]model.Document 当前活动的独立试券快照
*/
func (p *Pipeline) itemEvidence(batch agentBatch, item agentItem, pages []model.Document) ([]model.Document, map[string]model.Document) {
	// pages 是整批共享的访问记录。每个条目单独建立可达集合，不能直接信任模型或远端给出的 Parent。
	var docs []model.Document
	carts := map[string]model.Document{}
	counts := map[string]int{}
	sessions := map[string]uint{}
	for _, d := range pages {
		counts[d.ID]++
		// 同一隔离会话不能为两个套餐（即使分属不同活动）提供试券证据。
		if d.SessionID != "" {
			if owner, used := sessions[d.SessionID]; used && owner != d.OptionID {
				sessions[d.SessionID] = 0
			} else {
				sessions[d.SessionID] = d.OptionID
			}
		}
	}
	parents := map[string]string{}
	depth := map[string]int{}
	for _, url := range item.URLs {
		parents[url] = ""
		depth[url] = 0
	}
	// 独立重建四跳以内的最短已知路径，不接受模型自报的父链或域名授权。
	observe := func(d model.Document) {
		n := depth[d.URL] + 1
		if n > 4 {
			return
		}
		for _, link := range d.Links {
			if old, ok := depth[link]; !ok || n < old {
				parents[link], depth[link] = d.URL, n
			}
		}
	}
	if item.Document != nil {
		// 脱敏邮件本身可以作为证据，但其中的收件人专属链接不能成为继续访问的起点。
		d := *item.Document
		docs = append(docs, d)
		if !batch.Email {
			parents[d.URL], depth[d.URL] = "", 0
			observe(d)
		}
	}
	// 按实际访问次序扩展可达集合：只有先被采信的页面才能为后续页面提供入口。
	for _, d := range pages {
		// 旧版公开网页仍可用 URL 和引文核验；带 ID 的快照必须唯一且属于当前任务。
		if d.ID != "" && (counts[d.ID] != 1 || d.TaskID != batch.ID) {
			continue
		}
		u, ok := publicURL(d.URL)
		if !ok || batch.Email && batch.Kind != "review" {
			continue
		}
		if d.View == "cart" || d.OptionID != 0 || d.Phase != "" {
			// 商品入口固定，后续页面可以在授权站点内跳转或原地变化。购物车永远不能冒充普通官网证据。
			if d.View != "cart" || !batch.Cart || !batch.Browser || batch.Kind != "review" || !slices.Contains(batch.Hosts, u.Hostname()) ||
				d.ID == "" || d.OptionID == 0 || sessions[d.SessionID] != d.OptionID ||
				d.CapturedAt == nil || d.Tool != "browser_snapshot" {
				continue
			}
			if !slices.ContainsFunc(item.Options, func(o reviewOption) bool {
				target, valid := publicURL(o.PurchaseURL)
				return valid && slices.Contains(batch.Hosts, target.Hostname()) && o.ID == d.OptionID &&
					o.Coupon != "" && o.PurchaseURL == d.ProductURL
			}) {
				continue
			}
			// 父链只允许指向同一隔离会话更早的记录。重启后新建的会话不能沿用旧页面。
			if d.ParentID != "" {
				parent, ok := carts[d.ParentID]
				if !ok || parent.SessionID != d.SessionID || parent.OptionID != d.OptionID || d.CapturedAt.Before(*parent.CapturedAt) {
					continue
				}
			}
			carts[d.ID] = d
			continue
		}
		// 公开页面可以跨站下钻；第三方页面不能刷新本商家的活动有效期。
		parent, seen := parents[d.URL]
		if !seen || !verificationPage(u) {
			continue
		}
		d.Parent = parent
		observe(d)
		if batch.Kind == "review" && !slices.Contains(batch.Hosts, u.Hostname()) {
			continue
		}
		// 官网身份由 Go 当前清单授予，模型和工具响应都无权直接声明。
		owner := p.merchantHost[u.Hostname()].ID
		bound := p.sourceByID[batch.Source].Merchant
		d.Official = owner != "" && (bound == "" || bound == owner)
		docs = append(docs, d)
	}
	return docs, carts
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
@Return err error 业务写入错误
*/
func (p *Pipeline) applyBatch(ctx context.Context, db *store.Store, task *model.AgentTask, out batchOutput, now time.Time) error {
	// 以持久化的输入为准遍历，不能按模型返回的顺序、条数或自报版本更新业务数据。
	// db 属于 SyncTask 的事务。业务错误返回给外层回滚；证据不足只让对应条目重试。
	var batch agentBatch
	if err := json.Unmarshal(task.Payload, &batch); err != nil {
		return err
	}
	var retry []agentItem
	for n, item := range batch.Items {
		// 默认保留待重试，只有明确通过校验、确认跳过或版本过期时才改写。
		info := &task.Items[n]
		info.Status = "retry"
		// 管理端只展示已通过校验的证据域名，不展示购物车参数、邮件地址或正文。
		recordEvidence := func(raw string) {
			host := "email"
			if u, ok := publicURL(raw); ok {
				host = u.Hostname()
			} else if !batch.Email {
				return
			}
			if !slices.Contains(info.Evidence, host) {
				info.Evidence = append(info.Evidence, host)
			}
		}
		// 每个输入必须恰好匹配一条回答。重复 ID 与漏答一样处理，不随意挑选其中一条。
		var d decision
		for _, result := range out.Results {
			if result.ID != item.ID {
				continue
			}
			if d.ID != "" {
				d = decision{}
				break
			}
			d = result
		}
		docs, carts := p.itemEvidence(batch, item, out.Documents)
		if batch.Kind == "review" {
			// 在任务执行期间，上新、人工操作或定时到期都可能推进修订号。旧结论不能覆盖新状态。
			c, err := db.Campaign(ctx, item.ID)
			if err != nil {
				return err
			}
			if c.ID == 0 || c.MerchantID != task.Merchant || c.Terminal() || strconv.Itoa(int(c.Revision)) != item.Version {
				info.Status = "stale"
				continue
			}
			opts, err := db.Options(ctx, []uint{c.ID})
			if err != nil {
				return err
			}
			// 试券结论只由程序校验过的快照生成，不接受模型自行填写的核验方式和套餐变更。
			var r store.Review
			if len(d.Review.Coupons) > 0 && batch.Cart {
				r, info.Coupons = validateCoupons(c, opts, carts, d.Review.Coupons)
			} else {
				r = validateReview(c, opts, docs, d.Review)
			}
			if d.Status == "accepted" {
				// 共享页面可能含多个活动，不能仅凭页面中出现过标题就采信另一活动的引文。
				if r.Method == "website" && (len(opts) == 0 || opts[0].Terms.Coupon == "") &&
					!strings.Contains(labelKey(r.Quote), labelKey(c.Title)) {
					r.Verdict = "unknown"
				}
				info.Summary = r.Verdict
				if r.Verdict != "unknown" {
					recordEvidence(r.URL)
					if err = db.Reviewed(ctx, c, r, now); err != nil {
						return err
					}
					info.Status = "applied"
				}
			}
			if info.Status == "retry" {
				// 无法核实只改下次检查时间，不能延长隐藏或停追的期限。
				if err = db.DelayReview(ctx, c, now.Add(15*time.Minute)); err != nil {
					return err
				}
			}
		} else {
			// 同一论坛候选可能换了来源或正文。旧结果失效时也不能消费新版本。
			c, err := db.GetCandidate(ctx, item.ID)
			if err != nil {
				return err
			}
			if c.Hash != item.Version || c.SourceID != batch.Source || c.ProcessedHash == c.Hash {
				info.Status = "stale"
				continue
			}
			var offers []model.OfferWithEvidence
			switch d.Status {
			case "skipped":
				// 没有读到证据或本批出现工具故障时，不能把“读不到”当作“没有优惠”。
				if len(docs) > 0 && !slices.ContainsFunc(task.Events, func(e model.AgentEvent) bool { return e.Step == "tool_failed" }) {
					info.Status = "skipped"
				}
			case "accepted":
				// 模型接受不等于已发布。至少一份报价通过独立校验，才可消费这个候选版本。
				offers = p.batchOffers(p.sourceByID[batch.Source], c, docs, d.Offers, batch.AsOf)
				info.Count = len(offers)
				if info.Count > 0 {
					info.Status = "applied"
					info.Summary = offers[0].Title
					for _, offer := range offers {
						recordEvidence(offer.Evidence.URL)
					}
				}
			}
			// 合法跳过也调用 Publish，以空报价列表推进 ProcessedHash；待重试则仅写退避时间。
			if info.Status == "retry" {
				if err = db.ScheduleRetry(ctx, c, now.Add(15*time.Minute)); err != nil {
					return err
				}
			} else if err = db.Publish(ctx, c, offers); err != nil {
				return err
			}
		}
		// 即使执行器返回 succeeded，Go 仍可能因证据不完整将本地状态降为 partial。
		if info.Status == "retry" {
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
			return err
		}
		task.Payload = payload
	}
	return nil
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
	// 同一 URL 可能对应多个分页片段或截图。每份报价必须由其中一份文档独立支持。
	var offers []model.OfferWithEvidence
	for _, draft := range drafts {
		for i, d := range docs {
			if !sameEvidenceURL(d.URL, draft.EvidenceURL) || draft.EvidenceID != "" && draft.EvidenceID != d.ID {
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
			o := p.acceptOffer(s, c, d, path, draft, at)
			if o == nil {
				continue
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
