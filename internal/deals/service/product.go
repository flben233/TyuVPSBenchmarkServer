package service

import (
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// 参数名只用于提取原链接中存在的公开标识，不能据此拼接购物车或推断实际账期。
// 保留 pid 在默认列表中的优先级，让存量套餐继续使用同一商品键和比价历史。
var productKeys = []string{"pid", "product_id", "product", "plan_id", "sku"}
var productValue = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,128}$`)
var settlementKeys = []string{"gid", "billingcycle", "cycle", "period", "location", "region", "currency"}
var privateParam = regexp.MustCompile(`(?i)token|session|password|email|user|customer|account|recipient|subscriber|contact|auth|track|utm_|click|affiliate|^(?:aff|ref|uid|sid|cid)$|secret|signature`)

/*
publicParam
@Description 仅允许公开商品及结算参数从邮件进入候选，跟踪参数不能由清单放行。
@Create OpenCode 2026-12-13
@Param key string 原始参数名
@Return ok bool 是否允许保留
*/
func (m Merchant) publicParam(key string) bool {
	return !privateParam.MatchString(key) && (slices.Contains(productKeys, key) || slices.Contains(settlementKeys, key) ||
		slices.Contains(m.ProductParams, key) || slices.Contains(m.PublicParams, key))
}

/*
protectedParam
@Description 推广规则不能覆盖购买操作、商品标识或影响结算的字段。
@Create OpenCode 2026-12-13
@Param key string 推广参数名
@Return protected bool 是否属于受保护字段
*/
func (m Merchant) protectedParam(key string) bool {
	for _, k := range slices.Concat(productKeys, settlementKeys, m.ProductParams, m.PublicParams, []string{"a", "action", "promocode", "coupon"}) {
		if strings.EqualFold(key, k) {
			return true
		}
	}
	return false
}

/*
directProduct
@Description 从已观察到的原商品链接剔除推广和跟踪参数，保留实际配置选项。
@Create OpenCode 2026-12-13
@Param raw string 原始购买链接
@Return direct string 供复查使用的直链
*/
func (m Merchant) directProduct(raw string) string {
	u, valid := publicURL(raw)
	if !valid {
		return ""
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return ""
	}
	for k := range q {
		if privateParam.MatchString(k) || m.Affiliate != nil && strings.EqualFold(k, m.Affiliate.Parameter) {
			q.Del(k)
		}
	}
	u.RawQuery = q.Encode()
	return u.String()
}

/*
productID
@Description 优先使用明确的商品参数，再用有证据的 SKU 或独立详情页。无法区分时由调用方按套餐名称归并。
@Create OpenCode 2026-12-13
@Param raw string 已在文档中核实的地址
@Param sku string 经核实的商品编号
@Param evidence string 原活动页，不能作为所有卡片的共同商品 ID
@Return id string 商家内的稳定标识
*/
func (m Merchant) productID(raw, sku, evidence string) string {
	u, ok := publicURL(m.directProduct(raw))
	if ok {
		keys := m.ProductParams
		if m.Affiliate != nil && m.Affiliate.ProductParam != "" {
			keys = slices.Concat(keys, []string{m.Affiliate.ProductParam})
		}
		q := u.Query()
		for _, k := range slices.Concat(keys, productKeys) {
			if v := q[k]; len(v) == 1 && productValue.MatchString(v[0]) && !privateParam.MatchString(k) {
				return k + ":" + labelKey(v[0])
			}
		}
	}
	if sku != "" {
		return "sku:" + labelKey(sku)
	}
	// 不用带未知查询参数的地址或共享购物车页面做商品身份。
	if ok && u.RawQuery == "" && u.Fragment == "" && verificationPage(u) &&
		strings.Contains(strings.Trim(u.Path, "/"), "/") && canonicalURL(u.String()) != canonicalURL(evidence) {
		return "url:" + hashText(u.Host, strings.TrimRight(u.Path, "/"))
	}
	return ""
}
