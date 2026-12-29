// Package deals 向主服务注册 VPS 优惠路由。
package deals

import (
	"os"

	"VPSBenchmarkBackend/internal/auth"
	"VPSBenchmarkBackend/internal/common"
	"VPSBenchmarkBackend/internal/deals/handler"

	"github.com/gin-gonic/gin"
)

/*
init
@Description 向公共路由初始化器登记优惠模块。
@Create ShirakawaTyu 2026-12-09 23:51:40
*/
func init() {
	common.RegisterRoutes(RegisterRoute)
}

/*
RegisterRoute
@Description 分开注册公开列表与同时要求登录及管理员权限的接口。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param base string 接口路径前缀
@Param r *gin.Engine 应用路由引擎
@Modify description 将来源清单的上传与导出置于管理员鉴权组。
@Modify description 增加仅管理员可用的任务列表和 MCP 探测路由。
*/
func RegisterRoute(base string, r *gin.Engine) {
	// 公开入口只返回经过可见性筛选的活动。来源配置、执行记录和所有写操作都要通过两层鉴权。
	r.Group(base).GET("/deals", handler.ListDeals)
	r.GET(base+"/deals/sitemap", handler.PageLinks)
	r.GET(base+"/deals/merchants/:host", handler.MerchantPage)
	r.GET(base+"/deals/:id", handler.DealPage)
	// 内网只读工具独立鉴权，不经公开列表缓存。
	r.POST("/internal/deals/mcp", gin.WrapH(handler.CatalogMCP(common.GetDB(), os.Getenv("DEALS_INTERNAL_TOKEN"))))
	admin := r.Group(base+"/admin/deals", auth.GetJWTMiddleware(), auth.GetAdminMiddleware())
	admin.GET("", handler.Overview)
	admin.GET("/campaigns", handler.AdminCampaigns)
	admin.GET("/campaigns/:id", handler.AdminDetail)
	admin.GET("/tasks", handler.Tasks)
	admin.GET("/mcp-health", handler.MCPHealth)
	admin.POST("", handler.Manage)
	admin.GET("/sources", handler.ExportSources)
	admin.POST("/sources", handler.ImportSources)
	admin.GET("/merchants", handler.ExportMerchants)
	admin.POST("/merchants", handler.ImportMerchants)
}
