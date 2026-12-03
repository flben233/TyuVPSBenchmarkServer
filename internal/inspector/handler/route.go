package handler

import (
	"VPSBenchmarkBackend/internal/common"
	"VPSBenchmarkBackend/internal/inspector/request"
	"VPSBenchmarkBackend/internal/inspector/service"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
)

// PutRouteData
//
// @Summary Put Inspect Route Data
// @Description Report return-route trace results for the three ISP targets (called by the agent)
// @Tags inspector
// @Accept json
// @Produce json
// @Security None
// @Param request body request.PutRouteRequest true "Route records per ISP target"
// @Success 200 {object} common.APIResponse[any]
// @Router /inspector/data/route [post]
func PutRouteData(ctx *gin.Context) {
	ctx.Request.Body = http.MaxBytesReader(ctx.Writer, ctx.Request.Body, 64<<10)
	var req request.PutRouteRequest
	if err := ctx.ShouldBindJSON(&req); err != nil {
		ctx.JSON(http.StatusBadRequest, common.Error(common.BadRequestCode, err.Error()))
		return
	}

	err := service.PutRouteData(req.HostID, req.Routes)
	if err != nil {
		common.DefaultErrorHandler(ctx, err)
		return
	}

	ctx.JSON(http.StatusOK, common.Success[any](nil))
}

// GetHostRoutes
//
// @Summary Get Inspect Host Route Records
// @Description Query the return-route records of one of the current user's inspector hosts
// @Tags inspector
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path int true "Host ID"
// @Success 200 {object} common.APIResponse[[]response.RouteRecordData]
// @Router /inspector/hosts/routes/{id} [get]
func GetHostRoutes(ctx *gin.Context) {
	hostID, err := strconv.ParseInt(ctx.Param("id"), 10, 64)
	if err != nil {
		ctx.JSON(http.StatusBadRequest, common.Error(common.BadRequestCode, "Invalid host ID"))
		return
	}

	userID, exists := ctx.Get("user_id")
	if !exists {
		ctx.JSON(http.StatusUnauthorized, common.Error(common.BadRequestCode, "User not authenticated"))
		return
	}

	routes, err := service.GetHostRoutes(userID.(int64), hostID)
	if err != nil {
		common.DefaultErrorHandler(ctx, err)
		return
	}

	ctx.JSON(http.StatusOK, common.Success(routes))
}
