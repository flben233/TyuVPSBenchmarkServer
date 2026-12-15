package service

import (
	"context"
	"crypto/subtle"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"VPSBenchmarkBackend/internal/deals/model"
	"VPSBenchmarkBackend/internal/deals/store"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"gorm.io/gorm"
)

/*
CatalogMCP
@Description 为上新提供原生只读 MCP，历史条款只用于关联，不能充当本轮证据。
@Create OpenCode 2026-12-15
@Param db *gorm.DB 业务库
@Param token string 内网服务令牌
@Return handler http.Handler 无状态 Streamable HTTP 服务
*/
func CatalogMCP(db *gorm.DB, token string) http.Handler {
	token = strings.TrimSpace(token)
	s := server.NewMCPServer("deals", "1", server.WithToolCapabilities(false))
	common := []mcp.ToolOption{
		mcp.WithReadOnlyHintAnnotation(true),
		mcp.WithString("domain", mcp.Required(), mcp.Description("Observed merchant domain, e.g. virmach.com")),
		mcp.WithInteger("page", mcp.Min(1), mcp.Description("One-based page, default 1")),
	}
	// 两种查询都绑定商家；知道活动编号不能跨商家读取。
	lookup := func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		host := strings.ToLower(strings.TrimSpace(req.GetString("domain", "")))
		page := req.GetInt("page", 1)
		id := req.GetInt("campaign_id", 0)
		if _, ok := publicURL("https://" + host); !ok || strings.ContainsAny(host, "/?#@:") || id < 0 ||
			page < 1 || page > 100000 || (req.Params.Name == "get_campaign") != (id > 0) {
			return mcp.NewToolResultError("Invalid domain, page or campaign_id"), nil
		}
		data, err := store.Catalog(ctx, db, model.SiteRoot(host), autoID(host), uint(id), page, req.GetString("coupon", ""), req.GetString("source_url", ""))
		if err != nil {
			return mcp.NewToolResultError("Catalog unavailable; retry later"), nil
		}
		// 历史商品链接也须去掉会话、追踪和推广参数。
		for _, campaign := range data.Campaigns {
			for i := range campaign.Options {
				o := &campaign.Options[i]
				o.PurchaseURL = (Merchant{}).directProduct(o.PurchaseURL)
			}
		}
		return mcp.NewToolResultJSON(data)
	}
	s.AddTool(mcp.NewTool("search_campaigns", append(common,
		mcp.WithDescription("Search this merchant before publishing. Includes inactive history and up to three sample options per event. Follow next_page or filter by exact coupon or source_url."),
		mcp.WithString("coupon"), mcp.WithString("source_url"))...), lookup)
	s.AddTool(mcp.NewTool("get_campaign", append(common,
		mcp.WithDescription("Read existing options and checkout terms for one campaign. Follow next_page for more options. Never use history as fresh evidence."),
		mcp.WithInteger("campaign_id", mcp.Required(), mcp.Min(1)))...), lookup)
	h := server.NewStreamableHTTPServer(s, server.WithStateLess(true), server.WithDisableStreaming(true), server.WithMaxRequestBodyBytes(16384))
	// 凭据只由 MCP 客户端发送，不作为模型参数。
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r)
	})
}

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
	checked := map[string]bool{}
	for _, item := range offers {
		id := item.Record.MerchantID
		if checked[id] {
			continue
		}
		hosts := slices.Concat(p.merchantByID[id].Hosts, []string{item.Host})
		latest, err := a.db.LatestCampaign(ctx, id)
		if err != nil {
			return false, err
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
