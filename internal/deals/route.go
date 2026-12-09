package deals

import (
	"VPSBenchmarkBackend/internal/common"
	"VPSBenchmarkBackend/internal/deals/handler"

	"github.com/gin-gonic/gin"
)

func init() {
	common.RegisterRoutes(RegisterRoute)
}

func RegisterRoute(base string, r *gin.Engine) {
	r.Group(base).GET("/deals", handler.ListDeals)
}
