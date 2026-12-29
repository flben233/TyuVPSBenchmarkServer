package handler

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"VPSBenchmarkBackend/internal/common"
	"VPSBenchmarkBackend/internal/deals/service"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

func pageResponse(c *gin.Context, data any, err error) {
	switch {
	case err == nil:
		c.JSON(http.StatusOK, common.Success(data))
	case errors.Is(err, gorm.ErrRecordNotFound):
		c.JSON(http.StatusNotFound, common.Error(404, "page not found"))
	default:
		c.JSON(http.StatusServiceUnavailable, common.Error(common.InternalErrorCode, "page unavailable"))
	}
}

// DealPage 公开活动详情。归并后返回目标活动的 ID，网页据此永久跳转。
// @Summary 查询公开优惠详情
// @Tags deals
// @Param id path int true "活动 ID"
// @Success 200 {object} common.APIResponse[response.Deal]
// @Failure 404,503 {object} common.APIResponse[any]
// @Router /deals/{id} [get]
func DealPage(c *gin.Context) {
	id, err := strconv.ParseUint(c.Param("id"), 10, 63)
	if err != nil || id == 0 {
		pageResponse(c, nil, gorm.ErrRecordNotFound)
		return
	}
	item, err := service.DealPage(c.Request.Context(), uint(id))
	pageResponse(c, item, err)
}

// MerchantPage 公开商家资料、优惠及关联报告。
// @Summary 查询商家主页
// @Tags deals
// @Param host path string true "注册官网域名"
// @Param page query int false "活动页码"
// @Success 200 {object} common.APIResponse[response.MerchantPage]
// @Failure 404,503 {object} common.APIResponse[any]
// @Router /deals/merchants/{host} [get]
func MerchantPage(c *gin.Context) {
	page, err := strconv.Atoi(c.DefaultQuery("page", "1"))
	if err != nil || page < 1 || page > 100000 {
		pageResponse(c, nil, gorm.ErrRecordNotFound)
		return
	}
	item, err := service.MerchantPage(c.Request.Context(), strings.ToLower(c.Param("host")), page)
	pageResponse(c, item, err)
}

// PageLinks 仅返回可索引内容的路径和时间。
// @Summary 获取公开内容站点地图
// @Tags deals
// @Success 200 {object} common.APIResponse[[]response.PageLink]
// @Failure 503 {object} common.APIResponse[any]
// @Router /deals/sitemap [get]
func PageLinks(c *gin.Context) {
	items, err := service.PageLinks(c.Request.Context())
	pageResponse(c, items, err)
}
