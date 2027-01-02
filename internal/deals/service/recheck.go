package service

import (
	"context"
	"strings"
	"time"

	"VPSBenchmarkBackend/internal/deals/model"
	"VPSBenchmarkBackend/internal/deals/store"
)

/*
Recheck
@Description 独立于上新周期，按来源和商家将到期活动及售罄库存组批复查。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param ctx context.Context 请求上下文和取消信号
@Param now time.Time 本轮处理时间
@Return err error 失败原因，成功为 nil
@Modify description 复查期间固定来源配置，导入时取消旧任务。
@Modify description 按商家和来源组批异步复查。
*/
func (p *Pipeline) Recheck(ctx context.Context, now time.Time) error {
	if !p.recheckMu.TryLock() {
		return nil
	}
	defer p.recheckMu.Unlock()
	ctx, done := p.jobContext(ctx)
	defer done()
	now = now.UTC()
	// Due 先做不依赖模型的状态切换，再选出仍需追踪的活动。预算不足也不能阻止到期下架。
	rows, err := p.store.Due(ctx, now)
	if err != nil {
		return err
	}
	return p.batchReviews(ctx, rows, now)
}

// reviewOption 带本地明细 ID 的复查输入。
type reviewOption struct {
	ID               uint   `json:"id"` // 记录标识
	model.OfferTerms        // 套餐及结算条款
	Stock            string `json:"stock"` // 复查前的库存状态
}

/*
reviewResult
@Description 活动语义、库存、价格与券码由模型判断；只按本次任务的套餐 ID 映射变更、摘要、经校验的推广链接与复查监控链接。
@Create OpenCode 2026-12-15
@Param item agentItem 原始复查输入
@Param m Merchant 当前商家档案，用于校验推广链接
@Param communityHosts []string 社区来源域名，禁止进入监控链接
@Param r store.Review 模型给出的结论
@Return result store.Review 可提交的变更
@Return summaries []model.CouponCheck 验券摘要
*/
func reviewResult(item agentItem, m Merchant, communityHosts []string, r store.Review) (store.Review, []model.CouponCheck) {
	r.Method = "website"
	changes := make(map[uint]store.OptionReview)
	for _, o := range r.Options {
		changes[o.ID] = o
	}
	checks := make(map[uint]store.CouponVerification)
	for _, check := range r.Coupons {
		checks[check.OptionID] = check
	}
	r.Options = nil
	var summaries []model.CouponCheck
	// 按本次投递的套餐遍历，忽略其他活动的 ID。
	for _, o := range item.Options {
		change, found := changes[o.ID]
		if check, ok := checks[o.ID]; ok {
			r.Method = "cart"
			summaries = append(summaries, model.CouponCheck{OptionID: o.ID, Status: check.Status, Currency: check.Currency,
				Months: check.BillingMonths, Before: check.PriceBefore, After: check.PriceAfter})
			if check.Status == "applied" && change.Price == "" {
				change.Price, found = check.PriceAfter, true
			}
			if check.Status == "sold_out" {
				change.Availability, found = "sold_out", true
			}
		}
		if found {
			change.ID = o.ID
			// 复查生成的推广链接须通过与上新一致的商家域名校验，才写入新版本号。
			if m.Affiliate != nil && o.PurchaseURL != "" && change.AffiliateURL != "" && change.AffiliateURL != o.PurchaseURL {
				aff := m.Affiliate
				base, _ := publicURL(aff.URL)
				if u, ok := publicURL(change.AffiliateURL); ok && base != nil && (sameSite(m.Hosts, u.Hostname()) || model.SiteRoot(u.Hostname()) == model.SiteRoot(base.Hostname())) {
					change.AffiliateVersion = hashText(aff.URL, aff.Rule)
				} else {
					change.AffiliateURL = ""
				}
			} else {
				change.AffiliateURL = ""
			}
			r.Options = append(r.Options, change)
		}
	}
	switch r.Verdict {
	case "valid", "invalid", "sold_out":
	case "inventory":
		if len(r.Options) == 0 {
			r.Verdict = "unknown"
		}
	default:
		r.Verdict = "unknown"
	}
	r.CheckURLs = sanitizeCheckURLs(r.CheckURLs, communityHosts)
	r.Reason = limitText(strings.Trim(r.Reason+" · "+r.Quote, " ·"), 600)
	return r, summaries
}
