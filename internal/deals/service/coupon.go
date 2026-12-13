package service

import (
	"math/big"
	"regexp"
	"strconv"
	"strings"

	"VPSBenchmarkBackend/internal/deals/model"
	"VPSBenchmarkBackend/internal/deals/store"
)

// 这些规则检查结算结果，不依赖页面路由、表单文案或商城参数。
var (
	couponBlocked = regexp.MustCompile(`(?i)not (?:eligible|applicable|available for)|does not apply|minimum|sign in|log ?in required|cannot be combined|invalid (?:plan|region|product|configuration|currency|period)|(?:new|existing) customers only|不适用|不符合|门槛|满减|不可叠加|仅限新用户|登录后|请登录`)
	couponFailure = regexp.MustCompile(`(?i)\b(?:not|failed|invalid|expired|unsuccessful|rejected|removed)\b|未生效|未应用|无效|失败|失效|过期|撤销`)
	couponEnded   = regexp.MustCompile(`(?i)\b(?:expired|no longer valid|deactivated|disabled|invalid)\b|已过期|已失效|已停用|已作废`)
	ambiguousCost = regexp.MustCompile(`(?i)\b(?:tax|vat|subtotal|setup fee|add-on|per month equivalent|renew(?:s|al)?)\b|税费|附加费|月均|小计|安装费|续费`)
	couponNegated = regexp.MustCompile(`(?i)\b(?:not|never)\b|未过期|尚未|未失效|未停用`)
	couponEffect  = regexp.MustCompile(`(?i)\b(?:applied|redeemed|accepted|saved|discount(?:ed)?|savings|off)\b|折扣|生效|已应用|已使用|抵扣|优惠|已减|[-−]\s*[$￥€\d]`)
	explicitUnit  = regexp.MustCompile(`(?i)\b(?:USD|CAD|HKD|SGD|AUD|NZD|EUR|CNY|JPY|GBP|INR|RUB|TWD)\b`)
	decimalPrice  = regexp.MustCompile(`^[0-9]{1,9}(?:\.[0-9]{1,4})?$`)
	periodText    = regexp.MustCompile(`(?i)\b([0-9]+)\s*[- ]?(?:months?|mos?)\b|([0-9]+)\s*个?月|\b([0-9]+)\s*[- ]?years?\b|([0-9]+)\s*年|\b(?:monthly|month|mo|quarterly|semiannually|annually|annual|yearly|year|yr|biennially|triennially)\b|月付|季付|半年付|年付|两年付|三年付`)
	periodMonths  = map[string]int{"monthly": 1, "month": 1, "mo": 1, "月付": 1, "quarterly": 3, "季付": 3,
		"semiannually": 6, "半年付": 6, "annually": 12, "annual": 12, "yearly": 12, "year": 12, "yr": 12, "年付": 12,
		"biennially": 24, "两年付": 24, "triennially": 36, "三年付": 36}
)

/*
matchesPeriod
@Description 从页面实际展示的周期识别月数；同一引文含有冲突周期时拒绝调价。
@Create OpenCode 2026-12-13
@Param text string 当前报价引文
@Param months int 目标月数
@Return ok bool 是否明确匹配
*/
func matchesPeriod(text string, months int) bool {
	matches := periodText.FindAllStringSubmatch(strings.ToLower(text), -1)
	for _, m := range matches {
		n := periodMonths[m[0]]
		if m[1] != "" || m[2] != "" {
			n, _ = strconv.Atoi(m[1] + m[2])
		} else if m[3] != "" || m[4] != "" {
			years, _ := strconv.Atoi(m[3] + m[4])
			n = years * 12
		}
		if n != months {
			return false
		}
	}
	return months > 0 && len(matches) > 0
}

/*
cartTotal
@Description 核对同一段引文中的套餐、地区、整期币种和金额，避免把规格数字或税费当成实付价。
@Create OpenCode 2026-12-13
@Param t model.OfferTerms 原始套餐条件
@Param quote string 结算页连续原文
@Param price string 模型报告的实付价
@Return valid bool 是否可用于实付比较
*/
func cartTotal(t model.OfferTerms, quote, price string) bool {
	if !decimalPrice.MatchString(price) || !currencyCode.MatchString(t.Currency) || t.BillingMonths == nil ||
		!matchesPeriod(quote, *t.BillingMonths) || ambiguousCost.MatchString(quote) {
		return false
	}
	// 结算页可能只显示 SKU；必须至少能用套餐名或已知 SKU 对应到原商品。
	q := labelKey(quote)
	if (labelKey(t.Plan) == "" || !strings.Contains(q, labelKey(t.Plan))) && (t.SKU == "" || !strings.Contains(q, labelKey(t.SKU))) ||
		!strings.Contains(q, labelKey(t.Region)) {
		return false
	}
	for _, code := range explicitUnit.FindAllString(quote, -1) {
		if !strings.EqualFold(code, t.Currency) {
			return false
		}
	}
	// 金额必须紧邻币种，不能用同页的内存、月份或序号充当价格。
	unit := `\b` + t.Currency + `\b`
	switch t.Currency {
	case "USD":
		unit += `|(?:\bUS|^|[^A-Za-z])\$`
	case "EUR":
		unit += `|€`
	case "CNY":
		unit += `|人民币|￥`
	}
	money := regexp.MustCompile(`(?i)(?:` + unit + `)\s*(` + moneyPattern.String() + `)|(` + moneyPattern.String() + `)\s*(?:` + unit + `)`)
	// 同一引文出现原价、抵扣额等不同金额时，不能任取一个当实付。
	amounts := money.FindAllStringSubmatch(quote, -1)
	for _, m := range amounts {
		if !containsPrice(m[1]+m[2], price) {
			return false
		}
	}
	return len(amounts) > 0
}

/*
cartExcerpt
@Description 还原引文所在的完整行，不能截掉否定词、金额尾数或续费提示。浏览器将同一卡片的条件与金额拆成相邻段落时，允许带上前一行。
@Create OpenCode 2026-12-13
@Param text string 真实快照
@Param quote string 模型的连续引文
@Return excerpt string 可唯一定位的原文，歧义时为空
*/
func cartExcerpt(text, quote string) string {
	q := strings.Join(strings.Fields(quote), " ")
	if q == "" || len(q) > 4000 {
		return ""
	}
	// 只折叠空白，保留原行位置。相同金额在多行出现时必须由模型提供更完整的引文。
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = strings.Join(strings.Fields(line), " ")
	}
	body := strings.Join(lines, "\n")
	matches := regexp.MustCompile(strings.ReplaceAll(regexp.QuoteMeta(q), " ", `\s+`)).FindAllStringIndex(body, 2)
	if len(matches) != 1 {
		return ""
	}
	start := strings.LastIndexByte(body[:matches[0][0]], '\n') + 1
	end := matches[0][1]
	if n := strings.IndexByte(body[end:], '\n'); n >= 0 {
		end += n
	} else {
		end = len(body)
	}
	excerpt := body[start:end]
	if start > 0 && !periodText.MatchString(excerpt) && strings.HasPrefix(excerpt, "- paragraph ") {
		prev := body[:start-1]
		prev = prev[strings.LastIndexByte(prev, '\n')+1:]
		if strings.HasPrefix(prev, "- paragraph ") && !strings.ContainsAny(prev, "$€￥") && !explicitUnit.MatchString(prev) {
			excerpt = prev + "\n" + excerpt
		}
	}
	return excerpt
}

/*
checkCoupon
@Description 将一项试券结论绑定到程序记录的操作前后快照。无法核实的状态不得刷新活动有效期。
@Create OpenCode 2026-12-13
@Param t model.OfferTerms 数据库中的套餐条件
@Param v store.CouponVerification 模型提交的结论
@Param pages map[string]model.Document 当前条目可用的购物车证据
@Return status string 核验结论或待重试分类
*/
func checkCoupon(t model.OfferTerms, v store.CouponVerification, pages map[string]model.Document) string {
	if t.Coupon == "" || v.Coupon != t.Coupon {
		return "unknown"
	}
	// 这些分类仅用于说明重试原因，不允许影响活动状态。
	switch v.Status {
	case "login_required", "ineligible", "not_applicable", "minimum_not_met", "unavailable", "unknown":
		return v.Status
	}
	before, after := pages[v.BeforeID], pages[v.AfterID]
	v.BeforeQuote = cartExcerpt(before.Text, v.BeforeQuote)
	v.AfterQuote = cartExcerpt(after.Text, v.AfterQuote)
	if before.OptionID != v.OptionID || before.Phase != "before" || t.BillingMonths == nil ||
		v.BillingMonths != *t.BillingMonths || v.Currency != t.Currency || labelKey(v.Region) != labelKey(t.Region) ||
		v.BeforeQuote == "" || loginRequired.MatchString(before.Text) {
		return "unknown"
	}
	// 缺货发生在输入券码前。只修改明确指向该套餐的库存，不将缺货当作活动结束。
	if v.Status == "sold_out" && soldOutText.MatchString(v.BeforeQuote) &&
		strings.Contains(labelKey(v.BeforeQuote), labelKey(t.Plan)) && strings.Contains(labelKey(v.BeforeQuote), labelKey(t.Region)) &&
		matchesPeriod(v.BeforeQuote, v.BillingMonths) {
		return v.Status
	}
	if after.OptionID != v.OptionID || after.Phase != "after" || after.BeforeID != v.BeforeID ||
		after.SessionID != before.SessionID || after.ProductURL != before.ProductURL ||
		v.AfterQuote == "" || quoted(before.Text, v.AfterQuote) ||
		loginRequired.MatchString(after.Text) || couponBlocked.MatchString(after.Text) ||
		!cartTotal(t, v.BeforeQuote, v.PriceBefore) {
		return "unknown"
	}
	// 仅同会话且沿父链实际到达的操作前快照有效；同 URL 的不同状态不能混用。
	for cursor := after; cursor.ID != v.BeforeID; {
		if cursor.ParentID == "" {
			return "unknown"
		}
		cursor = pages[cursor.ParentID]
	}
	code := regexp.MustCompile(`(?:^|[^A-Za-z0-9_.-])` + regexp.QuoteMeta(t.Coupon) + `(?:$|[^A-Za-z0-9_-])`)
	if !code.MatchString(v.AfterQuote) {
		return "unknown"
	}
	if v.Status == "invalid" || v.Status == "expired" {
		// 券码和明确失效提示必须同一行。按钮禁用标记、另一张券的提示或资格限制不能结束活动。
		if couponNegated.MatchString(v.AfterQuote) || t.Eligibility != "" && t.Eligibility != "all" {
			return "unknown"
		}
		for _, line := range strings.Split(v.AfterQuote, "\n") {
			if code.MatchString(line) && couponEnded.MatchString(strings.ReplaceAll(line, "[disabled]", "")) {
				return v.Status
			}
		}
		return "unknown"
	}
	if v.Status != "applied" || couponFailure.MatchString(v.AfterQuote) || !couponEffect.MatchString(v.AfterQuote) ||
		!cartTotal(t, v.AfterQuote, v.PriceAfter) {
		return "unknown"
	}
	// 严格比较整期实付差额，不能靠输入框回显或浮点近似判断已生效。
	original, _ := new(big.Rat).SetString(v.PriceBefore)
	total, _ := new(big.Rat).SetString(v.PriceAfter)
	delta := new(big.Rat).Sub(original, total)
	if delta.Sign() <= 0 {
		return "unknown"
	}
	if v.Discount != "" {
		if !decimalPrice.MatchString(v.Discount) {
			return "unknown"
		}
		discount, _ := new(big.Rat).SetString(v.Discount)
		if delta.Cmp(discount) != 0 {
			return "unknown"
		}
	}
	return "applied"
}

/*
validateCoupons
@Description 多套餐活动按实际验券范围更新；只有所有套餐都明确失效时才结束整场活动。
@Create OpenCode 2026-12-13
@Param c model.Campaign 当前活动
@Param rows []model.Offer 当前所有套餐
@Param pages map[string]model.Document 已核实归属的快照
@Param checks []store.CouponVerification 逐项试券报告
@Return review store.Review 可落库的活动结论
@Return summaries []model.CouponCheck 脱敏的后台摘要
*/
func validateCoupons(c model.Campaign, rows []model.Offer, pages map[string]model.Document, checks []store.CouponVerification) (store.Review, []model.CouponCheck) {
	r := store.Review{Verdict: "unknown", Method: "cart", Reason: "匿名验券证据不足"}
	var summaries []model.CouponCheck
	byOption := map[uint]store.CouponVerification{}
	for _, check := range checks {
		// 重复报告有歧义，不能按模型给出的顺序决定使用哪一份。
		if _, duplicate := byOption[check.OptionID]; duplicate {
			byOption[check.OptionID] = store.CouponVerification{}
		} else {
			byOption[check.OptionID] = check
		}
	}
	applied, expired, sold := 0, 0, 0
	for _, o := range rows {
		if check, ok := byOption[o.ID]; ok {
			status := checkCoupon(o.Terms, check, pages)
			summary := model.CouponCheck{OptionID: o.ID, Status: status, Currency: o.Terms.Currency}
			if o.Terms.BillingMonths != nil {
				summary.Months = *o.Terms.BillingMonths
			}
			// 不直接采纳模型提交的 Options；仅从已核对的这一项生成变更。
			switch status {
			case "applied":
				applied++
				summary.Before, summary.After = check.PriceBefore, check.PriceAfter
				r.Options = append(r.Options, store.OptionReview{ID: o.ID, Price: check.PriceAfter})
				r.URL = pages[check.AfterID].URL
			case "expired", "invalid":
				expired++
				r.URL = pages[check.AfterID].URL
			case "sold_out":
				sold++
				r.Options = append(r.Options, store.OptionReview{ID: o.ID, Availability: "sold_out"})
				r.URL = pages[check.BeforeID].URL
			}
			summaries = append(summaries, summary)
		}
	}
	// 折扣生效并不等于有货。全售罄活动仍需公开库存证据才能恢复。
	switch {
	case expired > 0 && expired == len(rows):
		r.Verdict, r.Reason = "invalid", "优惠码已明确失效"
	case sold > 0 && sold == len(rows):
		r.Verdict, r.Reason = "sold_out", "所有套餐已售罄"
	case applied > 0 && c.State != model.Stock:
		r.Verdict, r.Reason = "valid", "匿名验券已确认折扣"
	case sold > 0:
		// 只确认了部分套餐的库存，不借此续期或重新展示失联的活动。
		r.Verdict, r.Reason = "inventory", "部分套餐已售罄，活动有效性待核验"
	}
	return r, summaries
}
