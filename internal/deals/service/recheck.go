package service

import (
	"context"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"VPSBenchmarkBackend/internal/deals/model"
	"VPSBenchmarkBackend/internal/deals/store"
)

var endedText = regexp.MustCompile(`(?i)(expired|no longer valid|(?:sale|promotion|campaign|offer) (?:has )?ended|(?:promo|coupon) code is invalid|已过期|已停用|已失效|活动已结束)`)
var availableText = regexp.MustCompile(`(?i)(\bin stock\b|\bavailable\b|order now|buy now|add to cart|有货|现货|补货|立即购买)`)
var loginRequired = regexp.MustCompile(`(?i)(sign in to|login required|must (?:login|log in)|not eligible|minimum (?:order|spend)|请先登录|登录后使用|不符合条件)`)
var couponApplied = regexp.MustCompile(`(?i)(applied|redeemed|accepted|折扣已生效|已使用|已应用)`)
var couponRejected = regexp.MustCompile(`(?i)(\bnot\b|\bfailed\b|invalid|expired|未生效|未应用|无效|失败|过期)`)
var billingCycles = map[int]string{1: "monthly", 3: "quarterly", 6: "semiannually", 12: "annually", 24: "biennially", 36: "triennially"}

/*
Recheck
@Description 独立于上新周期，按活动复查在架、隐藏和售罄库存，共享本轮公开页面缓存。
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
@Param cartURL string 购物车证据标识
@Param cartOption uint 试券的报价 ID
@Param r store.Review 待验证结论
@Return review store.Review 经核验的结论
*/
func validateReview(c model.Campaign, rows []model.Offer, docs []model.Document, cartURL string, cartOption uint, r store.Review) store.Review {
	unknown := store.Review{Verdict: "unknown", Reason: "缺少当前活动的有效证据"}
	ids := make([]uint, len(rows))
	for i, o := range rows {
		ids[i] = o.ID
	}
	i := slices.IndexFunc(docs, func(d model.Document) bool {
		return d.URL == r.URL && (quoted(d.Text, r.Quote) || (r.Image > 0 && r.Image <= len(d.Images) && r.Quote != ""))
	})
	if i < 0 || loginRequired.MatchString(r.Quote) {
		return unknown
	}
	text := docs[i].Text
	if r.Image > 0 {
		text = r.Quote
	}
	r.Method = "website"
	if cartURL != "" && r.URL == cartURL {
		r.Method = "cart"
		idx := slices.Index(ids, cartOption)
		if idx < 0 || rows[idx].Terms.Coupon == "" || loginRequired.MatchString(text) || !strings.Contains(labelKey(r.Quote), labelKey(rows[idx].Terms.Coupon)) {
			return unknown
		}
		if r.Verdict == "valid" && (!couponApplied.MatchString(r.Quote) || couponRejected.MatchString(r.Quote)) {
			return unknown
		}
	} else if len(rows) > 0 && rows[0].Terms.Coupon != "" {
		if !strings.Contains(labelKey(r.Quote), labelKey(rows[0].Terms.Coupon)) {
			return unknown
		}
	} else if !strings.Contains(labelKey(text), labelKey(c.Title)) {
		return unknown
	}
	switch r.Verdict {
	case "invalid":
		if !endedText.MatchString(r.Quote) || (r.Method != "cart" && len(rows) > 0 && rows[0].Terms.Coupon == "" && !strings.Contains(labelKey(r.Quote), labelKey(c.Title))) {
			return unknown
		}
	case "sold_out":
		if !soldOutText.MatchString(r.Quote) || r.Method == "cart" {
			return unknown
		}
	case "valid":
	default:
		return unknown
	}
	var valid []store.OptionReview
	for _, o := range r.Options {
		if r.Method == "cart" && o.ID != cartOption {
			continue
		}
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
		if !comparablePrice(t, o.Quote, o.Price) {
			o.Price = ""
		}
		valid = append(valid, o)
	}
	r.Options = valid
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
	months := *t.BillingMonths
	if months == 12 && (strings.Contains(q, "/year") || strings.Contains(q, "annually") && !strings.Contains(q, "semiannually") || strings.Contains(q, "年付")) {
		return true
	}
	if months == 1 && (strings.Contains(q, "/mo") || strings.Contains(q, "monthly") || strings.Contains(q, "月付")) {
		return true
	}
	return months > 0 && strings.Contains(q, strconv.Itoa(months)+"month")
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
	q := strings.Join(strings.Fields(quote), " ")
	return q != "" && strings.Contains(strings.Join(strings.Fields(text), " "), q)
}
