package handler

import (
	"errors"
	"log"
	"net/http"
	"strings"

	"VPSBenchmarkBackend/internal/common"
	"VPSBenchmarkBackend/internal/deals/request"
	"VPSBenchmarkBackend/internal/deals/service"

	"github.com/gin-gonic/gin"
)

func ListDeals(ctx *gin.Context) {
	req := request.ListDealsRequest{Page: 1, PageSize: 10}
	if err := ctx.ShouldBindQuery(&req); err != nil {
		ctx.JSON(http.StatusBadRequest, common.Error(common.InvalidParamCode, "invalid deals filters"))
		return
	}
	req.Keyword = strings.TrimSpace(req.Keyword)
	req.Region = strings.TrimSpace(req.Region)
	items, total, err := service.ListDeals(ctx.Request.Context(), req)
	if errors.Is(err, service.ErrStoreUnavailable) {
		ctx.JSON(http.StatusServiceUnavailable, common.Error(common.InternalErrorCode, "deals store unavailable"))
		return
	}
	if err != nil {
		log.Printf("deals list: %v", err)
		ctx.JSON(http.StatusInternalServerError, common.Error(common.InternalErrorCode, "could not list deals"))
		return
	}
	ctx.JSON(http.StatusOK, common.SuccessPaginated(items, total, req.Page, req.PageSize))
}

func Overview(c *gin.Context) {
	data, err := service.AdminOverview(c.Request.Context())
	if err != nil {
		common.DefaultErrorHandler(c, err)
		return
	}
	c.JSON(http.StatusOK, common.Success(data))
}

func Manage(c *gin.Context) {
	var r request.Manage
	if err := c.ShouldBindJSON(&r); err != nil || service.Manage(c.Request.Context(), c.GetInt64("user_id"), r) != nil {
		c.JSON(http.StatusBadRequest, common.Error(common.InvalidParamCode, "操作失败，请检查参数和活动状态"))
		return
	}
	c.JSON(http.StatusOK, common.Success(true))
}
