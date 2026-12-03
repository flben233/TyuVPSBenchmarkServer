package handler

import (
	"VPSBenchmarkBackend/internal/common"
	"VPSBenchmarkBackend/internal/inspector/request"
	"VPSBenchmarkBackend/internal/inspector/service"
	"net/http"

	"github.com/gin-gonic/gin"
)

// PutReturnPing accepts one group of ICMP measurements made by an Inspector agent.
// @Summary Report Inspector return ping
// @Tags inspector
// @Accept json
// @Produce json
// @Security None
// @Param request body request.PutReturnPingRequest true "ICMP samples by ISP"
// @Success 200 {object} common.APIResponse[any]
// @Router /inspector/data/return-ping [post]
func PutReturnPing(ctx *gin.Context) {
	ctx.Request.Body = http.MaxBytesReader(ctx.Writer, ctx.Request.Body, 4096)
	var req request.PutReturnPingRequest
	if err := ctx.ShouldBindJSON(&req); err != nil {
		ctx.JSON(http.StatusBadRequest, common.Error(common.BadRequestCode, err.Error()))
		return
	}
	if err := service.PutReturnPing(req); err != nil {
		common.DefaultErrorHandler(ctx, err)
		return
	}
	ctx.JSON(http.StatusOK, common.Success[any](nil))
}
