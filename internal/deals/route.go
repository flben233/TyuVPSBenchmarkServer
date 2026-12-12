package deals

import (
	"VPSBenchmarkBackend/internal/auth"
	"VPSBenchmarkBackend/internal/common"
	"VPSBenchmarkBackend/internal/deals/handler"

	"github.com/gin-gonic/gin"
)

func init() {
	common.RegisterRoutes(RegisterRoute)
}

func RegisterRoute(base string, r *gin.Engine) {
	r.Group(base).GET("/deals", handler.ListDeals)
	admin := r.Group(base+"/admin/deals", auth.GetJWTMiddleware(), auth.GetAdminMiddleware())
	admin.GET("", handler.Overview)
	admin.POST("", handler.Manage)
}
