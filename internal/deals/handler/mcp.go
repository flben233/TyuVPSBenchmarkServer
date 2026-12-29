package handler

import (
	"context"
	"crypto/subtle"
	"net/http"
	"strings"

	"VPSBenchmarkBackend/internal/deals/model"
	"VPSBenchmarkBackend/internal/deals/service"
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
		if !service.ValidHost(host) || id < 0 ||
			page < 1 || page > 100000 || (req.Params.Name == "get_campaign") != (id > 0) {
			return mcp.NewToolResultError("Invalid domain, page or campaign_id"), nil
		}
		data, err := store.Catalog(ctx, db, model.SiteRoot(host), service.AutoID(host), uint(id), page, req.GetString("coupon", ""), req.GetString("source_url", ""))
		if err != nil {
			return mcp.NewToolResultError("Catalog unavailable; retry later"), nil
		}
		// 历史商品链接也须去掉会话、追踪和推广参数。
		for _, campaign := range data.Campaigns {
			for i := range campaign.Options {
				o := &campaign.Options[i]
				o.PurchaseURL = service.DirectProductURL(o.PurchaseURL)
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
