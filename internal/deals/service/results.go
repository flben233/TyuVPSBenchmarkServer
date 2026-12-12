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
@Param pages []visited 程序记录的实际访问
@Return docs []model.Document 经核验的证据
@Return carts map[string]uint 购物车和报价的对应关系
*/
func (p *Pipeline) itemEvidence(batch agentBatch, item agentItem, pages []visited) ([]model.Document, map[string]uint) {
	var docs []model.Document
	carts := map[string]uint{}
	parents := map[string]string{}
	for _, url := range item.URLs {
		parents[url] = ""
	}
	if item.Document != nil {
		d := *item.Document
		docs = append(docs, d)
		if !batch.Email {
			parents[d.URL] = ""
			for _, link := range d.Links {
				parents[link] = d.URL
			}
		}
	}
	for _, page := range pages {
		d := page.Document
		u, ok := publicURL(d.URL)
		if !ok || !slices.Contains(batch.Hosts, u.Hostname()) {
			continue
		}
		if d.View == "cart" {
			if !batch.Browser || d.BeforeCoupon == "" || !strings.HasSuffix(d.URL, "#cart") {
				continue
			}
			if !slices.ContainsFunc(item.Options, func(o reviewOption) bool {
				target, valid := publicURL(o.PurchaseURL)
				if !valid || o.ID != page.OptionID || o.Coupon == "" || o.BillingMonths == nil || target.Host != u.Host || target.Path != u.Path {
					return false
				}
				cycle := billingCycles[*o.BillingMonths]
				q := u.Query()
				return cycle != "" && q.Get("billingcycle") == cycle && q.Get("pid") != "" && q.Get("pid") == target.Query().Get("pid") &&
					strings.Contains(labelKey(d.BeforeCoupon+" "+d.Text), labelKey(o.Region))
			}) {
				continue
			}
			// 同一个购物车 URL 无法单凭模型引文区分两个不同的报价。
			if id, exists := carts[d.URL]; exists && id != page.OptionID {
				carts[d.URL] = 0
				continue
			}
			carts[d.URL] = page.OptionID
		} else {
			parent, seen := parents[d.URL]
			if !seen || !verificationPage(u) {
				continue
			}
			d.Parent = parent
			for _, link := range d.Links {
				if _, ok := parents[link]; !ok {
					parents[link] = d.URL
				}
			}
		}
		d.Official = p.merchantHost[u.Hostname()].ID != ""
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
	var batch agentBatch
	if err := json.Unmarshal(task.Payload, &batch); err != nil {
		return err
	}
	var retry []agentItem
	for n, item := range batch.Items {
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
			c, err := db.Campaign(ctx, item.ID)
			if err != nil {
				return err
			}
			if c.ID == 0 || c.MerchantID != task.Merchant || !task.Shadow && (c.Terminal() || strconv.Itoa(int(c.Revision)) != item.Version) {
				info.Status = "stale"
				continue
			}
			opts, err := db.Options(ctx, []uint{c.ID})
			if err != nil {
				return err
			}
			if d.Status == "accepted" {
				cart := ""
				if _, ok := carts[d.Review.URL]; ok {
					cart = d.Review.URL
				}
				r := validateReview(c, opts, docs, cart, carts[cart], d.Review)
				// 共享页面可能含多个活动，不能仅凭页面中出现过标题就采信另一活动的引文。
				if r.Method == "website" && (len(opts) == 0 || opts[0].Terms.Coupon == "") &&
					!strings.Contains(labelKey(r.Quote), labelKey(c.Title)) {
					r.Verdict = "unknown"
				}
				info.Summary = r.Verdict
				if r.Verdict != "unknown" {
					recordEvidence(r.URL)
					info.Status = "validated"
					if !task.Shadow {
						if err = db.Reviewed(ctx, c, r, now); err != nil {
							return err
						}
						info.Status = "applied"
					}
				}
			}
			if info.Status == "retry" && !task.Shadow {
				if err = db.DelayReview(ctx, c, now.Add(15*time.Minute)); err != nil {
					return err
				}
			}
		} else {
			c, err := db.GetCandidate(ctx, item.ID)
			if err != nil {
				return err
			}
			if c.Hash != item.Version || c.SourceID != batch.Source || !task.Shadow && c.ProcessedHash == c.Hash {
				info.Status = "stale"
				continue
			}
			var offers []model.OfferWithEvidence
			switch d.Status {
			case "skipped":
				if len(docs) > 0 && !slices.ContainsFunc(task.Events, func(e model.AgentEvent) bool { return e.Step == "tool_failed" }) {
					info.Status = "skipped"
				}
			case "accepted":
				offers = p.batchOffers(p.sourceByID[batch.Source], c, docs, d.Offers, batch.AsOf)
				info.Count = len(offers)
				if info.Count > 0 {
					info.Status = "validated"
					info.Summary = offers[0].Title
					for _, offer := range offers {
						recordEvidence(offer.Evidence.URL)
					}
				}
			}
			if !task.Shadow {
				if info.Status == "retry" {
					if err = db.ScheduleRetry(ctx, c, now.Add(15*time.Minute)); err != nil {
						return err
					}
				} else {
					if err = db.Publish(ctx, c, offers); err != nil {
						return err
					}
					if info.Count > 0 {
						info.Status = "applied"
					}
				}
			}
		}
		if info.Status == "retry" {
			retry = append(retry, item)
			if task.State == "succeeded" {
				task.State = "partial"
			}
		}
	}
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
	var offers []model.OfferWithEvidence
	for _, draft := range drafts {
		for i, d := range docs {
			if d.URL != draft.EvidenceURL {
				continue
			}
			items := p.acceptOffers(s, c, []model.Document{d}, []extractedOffer{draft}, at, p.merchantHost)
			if len(items) == 0 {
				continue
			}
			o := items[0]
			parent := d.Parent
			for j := i - 1; j >= 0 && parent != ""; j-- {
				if docs[j].URL == parent {
					o.Evidence.Path = append(o.Evidence.Path, parent)
					parent = docs[j].Parent
				}
			}
			slices.Reverse(o.Evidence.Path)
			// 官网报价提供校验证据，同时保留引导到官网的原始社区帖或频道消息。
			if d.URL != c.Document.URL && !c.Document.Official && s.Kind != "email" && canonicalURL(c.Document.URL) != "" {
				_, kind := p.identifyMerchant(s, c.Author, c.Document, o.Record.Merchant)
				o.Additional = append(o.Additional, model.SourceEvidence{
					Key: hashText(kind, canonicalURL(c.Document.URL), ""), SourceID: s.ID, Kind: kind,
					Name: s.Name, URL: c.Document.URL, Author: c.Author, SeenAt: c.CollectedAt, DocumentHash: hashDocument(c.Document, ""),
				})
			}
			offers = append(offers, o)
			break
		}
	}
	return offers
}
