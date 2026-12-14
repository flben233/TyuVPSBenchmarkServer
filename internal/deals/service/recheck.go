package service

import (
	"context"
	"regexp"
	"slices"
	"strings"
	"time"

	"VPSBenchmarkBackend/internal/deals/model"
	"VPSBenchmarkBackend/internal/deals/store"
)

var endedText = regexp.MustCompile(`(?i)(expired|no longer valid|(?:sale|promotion|campaign|offer) (?:has )?ended|(?:promo|coupon) code is invalid|已过期|已停用|已失效|活动已结束)`)
var availableText = regexp.MustCompile(`(?i)(\bin stock\b|\bavailable\b|order now|buy now|add to cart|有货|现货|补货|立即购买)`)
var loginRequired = regexp.MustCompile(`(?i)(sign in to|login required|must (?:login|log in)|not eligible|minimum (?:order|spend)|请先登录|登录后使用|不符合条件)`)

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
validateReview
@Description 逐项校验复查返回的价格、库存、券码和原文证据。
@Create OpenCode 2026-12-12
@Param c model.Campaign 当前活动
@Param rows []model.Offer 活动下的报价
@Param docs []model.Document 本轮访问证据
@Param r store.Review 待验证结论
@Return review store.Review 经核验的结论
*/
func validateReview(c model.Campaign, rows []model.Offer, docs []model.Document, r store.Review) store.Review {
	// 默认按无法核验处理；只有本活动的有效证据才能续期、结束或改变库存。
	unknown := store.Review{Verdict: "unknown", Reason: "缺少当前活动的有效证据"}
	ids := make([]uint, len(rows))
	for i, o := range rows {
		ids[i] = o.ID
	}
	// URL 与引文必须命中同一份快照。登录、最低消费或用户资格限制不能证明券码失效。
	i := slices.IndexFunc(docs, func(d model.Document) bool {
		return (r.EvidenceID == "" || d.ID == r.EvidenceID) && sameEvidenceURL(d.URL, r.URL) &&
			(quoted(d.Text, r.Quote) || (r.Image > 0 && r.Image <= len(d.Images) && r.Quote != ""))
	})
	if i < 0 || loginRequired.MatchString(r.Quote) {
		return unknown
	}
	r.URL = docs[i].URL
	text := docs[i].Text
	if r.Image > 0 {
		text = r.Quote
	}
	// 这里只接收公开页面；匿名试券由 validateCoupons 逐套餐关联前后快照。
	r.Method = "website"
	if len(r.Coupons) > 0 {
		return unknown
	}
	if len(rows) > 0 && rows[0].Terms.Coupon != "" {
		if !strings.Contains(labelKey(r.Quote), labelKey(rows[0].Terms.Coupon)) {
			return unknown
		}
	} else if !strings.Contains(labelKey(text), labelKey(c.Title)) {
		return unknown
	}
	// 明确结束与全部售罄分开处理；单个购物车不能证明整个活动已经售罄。
	switch r.Verdict {
	case "invalid":
		if !endedText.MatchString(r.Quote) || (len(rows) > 0 && rows[0].Terms.Coupon == "" && !strings.Contains(labelKey(r.Quote), labelKey(c.Title))) {
			return unknown
		}
	case "sold_out":
		if !soldOutText.MatchString(r.Quote) {
			return unknown
		}
	case "valid":
	default:
		return unknown
	}
	// 活动结论与套餐明细分开校验。陌生、重复或无法归属的套餐变动不参与更新。
	var valid []store.OptionReview
	for _, o := range r.Options {
		idx := slices.Index(ids, o.ID)
		if idx < 0 || !quoted(text, o.Quote) || slices.ContainsFunc(valid, func(v store.OptionReview) bool { return v.ID == o.ID }) {
			continue
		}
		t := rows[idx].Terms
		if len(rows) > 1 && (!strings.Contains(labelKey(o.Quote), labelKey(t.Plan)) || (t.Region != "" && !strings.Contains(labelKey(o.Quote), labelKey(t.Region)))) {
			continue
		}
		if r.Verdict == "sold_out" && o.Availability != "sold_out" {
			continue
		}
		if o.Availability == "sold_out" && !soldOutText.MatchString(o.Quote) {
			continue
		}
		if o.Availability == "available" && (!availableText.MatchString(o.Quote) || soldOutText.MatchString(o.Quote)) {
			continue
		}
		// 价格无法比较时仍允许更新有证据的库存，不用空价覆盖现有条款。
		if !comparablePrice(t, o.Quote, o.Price) {
			o.Price = ""
		}
		valid = append(valid, o)
	}
	r.Options = valid
	// 多套餐必须逐一证明售罄。反过来恢复全售罄活动，至少要明确证明一个套餐已补货。
	if r.Verdict == "sold_out" && len(rows) > 1 && len(valid) != len(rows) {
		return unknown
	}
	if c.State == model.Stock && r.Verdict == "valid" && !slices.ContainsFunc(valid, func(v store.OptionReview) bool { return v.Availability == "available" }) {
		return unknown
	}
	r.Reason = limitText(r.Reason+" · "+r.Quote, 600)
	return r
}

/*
comparablePrice
@Description 同时核对金额、币种、周期和券码，避免误用配置数字或月均价。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param t model.OfferTerms 待核验的报价条款
@Param quote string 引用的证据片段
@Param price string 待核验的金额
@Return comparable bool 当前引文能否支持调价
*/
func comparablePrice(t model.OfferTerms, quote, price string) bool {
	// 同一段引文必须同时支持金额、原优惠码、币种和付款周期，不能拿月均价更新年付价。
	if !containsPrice(quote, price) || t.BillingMonths == nil || t.Currency == "" {
		return false
	}
	q := labelKey(quote)
	if t.Coupon != "" && !strings.Contains(q, labelKey(t.Coupon)) {
		return false
	}
	if !strings.Contains(q, labelKey(t.Currency)) && !(t.Currency == "USD" && strings.Contains(q, "$")) {
		return false
	}
	// 官网和试券使用相同的实际账期，避免半年付、两年付误命中年付。
	return matchesPeriod(quote, *t.BillingMonths)
}

/*
quoted
@Description 折叠空白后检查引文是否在本次证据中连续出现。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param text string 证据正文
@Param quote string 引用的证据片段
@Return found bool 引文是否来自当前正文
*/
func quoted(text, quote string) bool {
	// 允许换行与空白差异，不允许省略、翻译或跨段拼接。
	q := strings.Join(strings.Fields(quote), " ")
	return q != "" && strings.Contains(strings.Join(strings.Fields(text), " "), q)
}
