package handler

import (
	"errors"
	"io"
	"log"
	"net/http"

	"VPSBenchmarkBackend/internal/common"
	"VPSBenchmarkBackend/internal/deals/service"

	"github.com/gin-gonic/gin"
)

// ImportMerchants 上传 merchants.json 并按官网域名新增或局部更新商家。
// @Summary 上传 merchants.json
// @Description 按官网注册域新增或更新商家；未出现的可选字段保持原值，未列出的商家保留。文件最大 1 MiB。
// @Tags deals
// @Accept mpfd
// @Produce json
// @Security BearerAuth
// @Param file formData file true "包含 merchants 数组的 JSON 文件"
// @Success 200 {object} common.APIResponse[bool]
// @Failure 400,401,403,413,500 {object} common.APIResponse[any]
// @Router /admin/deals/merchants [post]
func ImportMerchants(c *gin.Context) {
	const limit = 1 << 20
	// 总请求额外预留 16 KiB 给 multipart 边界和头部，文件本身仍限制为 1 MiB。
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, limit+(16<<10))
	file, header, err := c.Request.FormFile("file")
	if err == nil {
		defer file.Close()
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) || (header != nil && header.Size > limit) {
		c.JSON(http.StatusRequestEntityTooLarge, common.Error(common.LimitExceededCode, "商家文件不能超过 1 MiB"))
		return
	}
	if err != nil {
		c.JSON(http.StatusBadRequest, common.Error(common.InvalidParamCode, "请选择 merchants.json 文件"))
		return
	}
	raw, err := io.ReadAll(file)
	if err != nil {
		c.JSON(http.StatusBadRequest, common.Error(common.InvalidParamCode, "无法读取商家文件"))
		return
	}
	// 格式或域名冲突反馈给管理员；存储层错误只记录在服务端。
	if err := service.ImportMerchants(c.Request.Context(), c.GetInt64("user_id"), raw); err != nil {
		var invalid *common.InvalidParamError
		if errors.As(err, &invalid) {
			c.JSON(http.StatusBadRequest, common.Error(common.InvalidParamCode, invalid.Error()))
			return
		}
		log.Printf("deals merchant import: %v", err)
		c.JSON(http.StatusInternalServerError, common.Error(common.InternalErrorCode, "保存商家失败"))
		return
	}
	c.JSON(http.StatusOK, common.Success(true))
}

// ExportMerchants 下载可重新导入的人工确认商家清单，不包含自动发现的未确认商家。
// @Summary 导出 merchants.json
// @Description 导出人工确认或编辑过的商家配置，格式与上传文件一致。
// @Tags deals
// @Produce json
// @Security BearerAuth
// @Success 200 {object} service.MerchantFile
// @Failure 401,403,503 {object} common.APIResponse[any]
// @Router /admin/deals/merchants [get]
func ExportMerchants(c *gin.Context) {
	file, err := service.ExportMerchants(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, common.Error(common.InternalErrorCode, "deals store unavailable"))
		return
	}
	c.Header("Cache-Control", "no-store")
	c.Header("Content-Disposition", `attachment; filename="merchants.json"`)
	c.IndentedJSON(http.StatusOK, file)
}
