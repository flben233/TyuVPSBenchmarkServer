package service

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"VPSBenchmarkBackend/internal/deals/model"
)

/*
bindReferences
@Description 同一候选共享一份活动快照，错误引用整项重试，不能退化成新增。
@Create OpenCode 2026-12-15
@Param ctx context.Context 对账上下文
@Param drafts []extractedOffer 本条目报价
@Return ok bool 引用是否有效
@Return err error 数据库错误
*/
func (a *batchApplication) bindReferences(ctx context.Context, drafts []extractedOffer) (bool, error) {
	campaigns := map[uint]*model.Campaign{}
	coupons := map[uint]string{}
	options := map[uint]model.Offer{}
	for i := range drafts {
		d := &drafts[i]
		if d.CampaignID == 0 {
			if d.OfferID != 0 || d.Unchanged || d.Revision != 0 {
				return false, nil
			}
			continue
		}
		// 从业务库读取原始键，终态、版本冲突和明确的期次差异一律不允许覆盖。
		c := campaigns[d.CampaignID]
		if c == nil {
			row, err := a.db.Campaign(ctx, strconv.FormatUint(uint64(d.CampaignID), 10))
			if err != nil {
				return false, err
			}
			if row.ID == 0 || row.Terminal() {
				return false, nil
			}
			c = &row
			campaigns[c.ID] = c
			rows, err := a.db.Options(ctx, []uint{c.ID})
			if err != nil {
				return false, err
			}
			if len(rows) == 0 {
				return false, nil
			}
			coupons[c.ID] = labelKey(rows[0].Terms.Coupon)
			for _, o := range rows {
				options[o.ID] = o
			}
		}
		if c.Revision != d.Revision || coupons[c.ID] != labelKey(d.Coupon) || d.Edition != "" && c.Edition != "" && labelKey(d.Edition) != labelKey(c.Edition) {
			return false, nil
		}
		// 旧库只存哈希。明确给出期次时必须能重建原键，不能合并不同期次。
		if d.Edition != "" && c.Edition == "" && hashText(c.MerchantID, labelKey(c.Title), labelKey(d.Edition), labelKey(d.Coupon)) != c.Key {
			return false, nil
		}
		d.target = c
		if d.OfferID == 0 {
			if d.Unchanged {
				return false, nil
			}
			continue
		}
		// 多次引用同一套餐、跨活动或变更了结算维度均不能覆盖历史。
		o, ok := options[d.OfferID]
		if !ok || o.CampaignID != c.ID || o.MerchantID != c.MerchantID || !sameVariant(o.Terms, d.OfferTerms) {
			return false, nil
		}
		// 同类商品编号明确冲突时，不能只因名称相似就覆盖另一款商品。
		if strings.HasPrefix(o.ProductID, "pid:") {
			product := (Merchant{}).productID(d.PurchaseURL, "", d.EvidenceURL)
			if strings.HasPrefix(product, "pid:") && o.ProductID != product {
				return false, nil
			}
		}
		// 售罄通知可能缺少部分维度；保留原来的限制，避免扩大适用范围。
		if d.Region == "" {
			d.Region = o.Terms.Region
		}
		if d.Eligibility == "" {
			d.Eligibility = o.Terms.Eligibility
		}
		delete(options, d.OfferID)
	}
	return true, nil
}

/*
sameVariant
@Description 允许套餐名称或商品标识变化，拒绝明确冲突的结算维度。
@Create OpenCode 2026-12-15
@Param old model.OfferTerms 原套餐
@Param next model.OfferTerms 新报价
@Return ok bool 是否兼容
*/
func sameVariant(old, next model.OfferTerms) bool {
	compatible := func(a, b string) bool { return a == "" || b == "" || labelKey(a) == labelKey(b) }
	return labelKey(old.Coupon) == labelKey(next.Coupon) && compatible(old.Region, next.Region) &&
		compatible(old.Currency, next.Currency) && compatible(old.Eligibility, next.Eligibility) &&
		(old.BillingMonths == nil || next.BillingMonths == nil || *old.BillingMonths == *next.BillingMonths)
}

/*
catalogCurrent
@Description 校验实际归属商家已查询；并发新增后让模型基于最新目录重新判断。
@Create OpenCode 2026-12-15
@Param ctx context.Context 对账上下文
@Param a *batchApplication 对账事务
@Param offers []model.OfferWithEvidence 已确认来源的报价
@Return ok bool 商家快照是否有效
@Return err error 数据库错误
*/
func (p *Pipeline) catalogCurrent(ctx context.Context, a *batchApplication, offers []model.OfferWithEvidence) (bool, error) {
	// 兼容滚动升级前已被旧执行器接收的结果。
	if a.catalog == nil {
		return true, nil
	}
	if a.initialLatest == nil {
		a.initialLatest = map[string]uint{}
	}
	checked := map[string]bool{}
	for _, item := range offers {
		id := item.Record.MerchantID
		if checked[id] {
			continue
		}
		hosts := slices.Concat(p.merchantByID[id].Hosts, []string{item.Host})
		// 同批事务内首条写入会推进数据库最大 ID；缓存本批写入前的初始水位，避免同批后续同商家条目被误判为并发新增。
		latest, cached := a.initialLatest[id]
		if !cached {
			var err error
			latest, err = a.db.LatestCampaign(ctx, id)
			if err != nil {
				return false, err
			}
			a.initialLatest[id] = latest
		}
		if !slices.ContainsFunc(hosts, func(host string) bool {
			version, ok := a.catalog[model.SiteRoot(host)]
			return host != "" && ok && version == latest
		}) {
			return false, nil
		}
		checked[id] = true
	}
	return true, nil
}
