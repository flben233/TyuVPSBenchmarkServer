package handler

import (
	"VPSBenchmarkBackend/internal/common"
	"VPSBenchmarkBackend/internal/report/request"
	"VPSBenchmarkBackend/internal/report/service"
	"errors"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// ListReports handles GET /report/data/list
// @Summary List Reports
// @Description Get paginated list of reports. Supports `page` and `page_size` query parameters.
// @Tags report
// @Accept json
// @Produce json
// @Param page query int false "Page number"
// @Param page_size query int false "Page size"
// @Success 200 {object} common.PaginatedResponse[[]response.ReportInfoResponse]
// @Failure 500 {object} common.APIResponse[any]
// @Router /report/data/list [get]
func ListReports(ctx *gin.Context) {
	page, _ := strconv.Atoi(ctx.DefaultQuery("page", "1"))
	pageSize, _ := strconv.Atoi(ctx.DefaultQuery("page_size", "10"))

	reports, total, err := service.ListReports(page, pageSize)
	if err != nil {
		common.DefaultErrorHandler(ctx, err)
		return
	}

	ctx.JSON(http.StatusOK, common.SuccessPaginated(reports, total, page, pageSize))
}

// GetReportDetails handles GET /report/data/details?id=xxx
// @Summary Get Report Details
// @Description Get full details of a report by ID.
// @Tags report
// @Accept json
// @Produce json
// @Param id query string true "Report ID"
// @Param images query string false "links 将内嵌 PNG 截图替换为独立图片 URL"
// @Success 200 {object} common.APIResponse[model.BenchmarkResult]
// @Failure 400 {object} common.APIResponse[any]
// @Failure 404 {object} common.APIResponse[any]
// @Failure 500 {object} common.APIResponse[any]
// @Router /report/data/details [get]
func GetReportDetails(ctx *gin.Context) {
	reportID := ctx.Query("id")
	if reportID == "" {
		ctx.JSON(http.StatusBadRequest, common.Error(common.BadRequestCode, "report ID is required"))
		return
	}

	report, err := service.GetReportDetails(reportID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			ctx.JSON(http.StatusNotFound, common.Error(404, "report not found"))
		} else {
			ctx.JSON(http.StatusInternalServerError, common.Error(common.InternalErrorCode, "could not load report"))
		}
		return
	}

	if ctx.Query("images") == "links" {
		service.LinkReportImages(report)
	}
	ctx.JSON(http.StatusOK, common.Success(report))
}

// GetReportImage 按需读取报告内嵌截图。
// @Summary 获取公开报告的 PNG 截图
// @Tags report
// @Produce png
// @Param id query string true "报告 ID"
// @Param index query int true "0 表示 Ping，其余从 1 开始表示去程路由截图"
// @Success 200 {file} file
// @Failure 404,500 {object} common.APIResponse[any]
// @Router /report/data/image [get]
func GetReportImage(ctx *gin.Context) {
	id := ctx.Query("id")
	index, err := strconv.Atoi(ctx.Query("index"))
	if err != nil || id == "" || index < 0 {
		ctx.Status(http.StatusNotFound)
		return
	}
	image, err := service.GetReportImage(ctx.Request.Context(), id, index)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		ctx.Status(http.StatusNotFound)
		return
	}
	if err != nil {
		ctx.Status(http.StatusInternalServerError)
		return
	}
	ctx.Header("Cache-Control", "public, max-age=3600")
	ctx.Header("X-Content-Type-Options", "nosniff")
	ctx.Data(http.StatusOK, "image/png", image)
}

// SearchReports handles GET /report/data/search
// @Summary Search Reports
// @Description Search reports by criteria. Accepts JSON body or query parameters. Supports pagination.
// @Tags report
// @Accept json
// @Produce json
// @Param request body request.SearchRequest false "Search filters"
// @Param page query int false "Page number"
// @Param page_size query int false "Page size"
// @Success 200 {object} common.PaginatedResponse[[]response.ReportInfoResponse]
// @Failure 500 {object} common.APIResponse[any]
// @Router /report/data/search [get]
// @Router /report/data/search [post]
func SearchReports(ctx *gin.Context) {
	var searchReq request.SearchRequest
	if err := ctx.ShouldBindJSON(&searchReq); err != nil {
		// If no JSON body, try query parameters
		keyword := ctx.Query("keyword")
		if keyword != "" {
			searchReq.Keyword = &keyword
		}
	}

	page, _ := strconv.Atoi(ctx.DefaultQuery("page", "1"))
	pageSize, _ := strconv.Atoi(ctx.DefaultQuery("page_size", "10"))

	reports, total, err := service.SearchReports(&searchReq, page, pageSize)
	if err != nil {
		common.DefaultErrorHandler(ctx, err)
		return
	}

	ctx.JSON(http.StatusOK, common.SuccessPaginated(reports, total, page, pageSize))
}

// GetAllMediaNames handles GET /report/data/media-names
// @Summary Get Media Names
// @Description Return all available media names for reports.
// @Tags report
// @Accept json
// @Produce json
// @Success 200 {object} common.APIResponse[[]string]
// @Failure 500 {object} common.APIResponse[any]
// @Router /report/data/media-names [get]
func GetAllMediaNames(ctx *gin.Context) {
	mediaNames, err := service.GetAllMediaNames()
	if err != nil {
		common.DefaultErrorHandler(ctx, err)
		return
	}

	ctx.JSON(http.StatusOK, common.Success(mediaNames))
}

// GetAllVirtualizations handles GET /report/data/virtualizations
// @Summary Get Virtualization Types
// @Description Return all virtualization types used in reports.
// @Tags report
// @Accept json
// @Produce json
// @Success 200 {object} common.APIResponse[[]string]
// @Failure 500 {object} common.APIResponse[any]
// @Router /report/data/virtualizations [get]
func GetAllVirtualizations(ctx *gin.Context) {
	virtualizations, err := service.GetAllVirtualizations()
	if err != nil {
		common.DefaultErrorHandler(ctx, err)
		return
	}

	ctx.JSON(http.StatusOK, common.Success(virtualizations))
}

// GetAllBackRouteTypes handles GET /report/data/backroute-types
// @Summary Get Backroute Types
// @Description Return all backroute types used in reports.
// @Tags report
// @Accept json
// @Produce json
// @Success 200 {object} common.APIResponse[[]string]
// @Failure 500 {object} common.APIResponse[any]
// @Router /report/data/backroute-types [get]
func GetAllBackRouteTypes(ctx *gin.Context) {
	routeTypes, err := service.GetAllBackRouteTypes()
	if err != nil {
		common.DefaultErrorHandler(ctx, err)
		return
	}

	ctx.JSON(http.StatusOK, common.Success(routeTypes))
}
