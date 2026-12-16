// Package handler 提供公开活动接口和管理员操作入口。
package handler

import (
	"errors"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"

	"VPSBenchmarkBackend/internal/common"
	"VPSBenchmarkBackend/internal/deals/request"
	"VPSBenchmarkBackend/internal/deals/service"

	"github.com/gin-gonic/gin"
)

// ListDeals 分页查询公开活动及其套餐、来源和可比价格历史。
// @Summary 查询 VPS 优惠活动
// @Description 在架活动按首次发现时间倒序。group_by=merchant 时按商家分页，total 为商家数，每家返回最新两条活动；用 merchant_id 单独查询该商家的全部匹配活动。
// @Tags deals
// @Produce json
// @Param filters query request.ListDealsRequest false "筛选与分页"
// @Success 200 {object} common.PaginatedResponse[[]response.Deal]
// @Failure 400,500,503 {object} common.APIResponse[any]
// @Router /deals [get]
func ListDeals(ctx *gin.Context) {
	// 先填默认分页，再让显式查询参数覆盖。
	req := request.ListDealsRequest{Page: 1, PageSize: 10}
	if err := ctx.ShouldBindQuery(&req); err != nil {
		ctx.JSON(http.StatusBadRequest, common.Error(common.InvalidParamCode, "invalid deals filters"))
		return
	}
	req.Keyword = strings.TrimSpace(req.Keyword)
	req.Region = strings.TrimSpace(req.Region)
	items, total, err := service.ListDeals(ctx.Request.Context(), req)
	// 区分尚未初始化与查询失败，不能将后端异常伪装成没有优惠。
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

// Overview 返回商家和来源健康状态。
// @Summary 优惠管理概览
// @Description 包含调度开关、来源版本与用量、商家追踪计数和操作日志。
// @Tags deals
// @Produce json
// @Security BearerAuth
// @Success 200 {object} common.APIResponse[response.AdminOverview]
// @Failure 401,403,500 {object} common.APIResponse[any]
// @Router /admin/deals [get]
func Overview(c *gin.Context) {
	// 总览包含不可公开的活动状态和审计记录，只通过管理员路由提供。
	data, err := service.AdminOverview(c.Request.Context())
	if err != nil {
		common.DefaultErrorHandler(c, err)
		return
	}
	c.JSON(http.StatusOK, common.Success(data))
}

// AdminCampaigns 返回活动摘要。
// @Summary 分页查询所有状态的优惠活动
// @Tags deals
// @Produce json
// @Security BearerAuth
// @Param filters query request.AdminFilter false "筛选与分页"
// @Success 200 {object} common.PaginatedResponse[[]model.Campaign]
// @Failure 400,401,403,500 {object} common.APIResponse[any]
// @Router /admin/deals/campaigns [get]
func AdminCampaigns(c *gin.Context) {
	f := request.AdminFilter{Page: 1, PageSize: 10}
	if err := c.ShouldBindQuery(&f); err != nil {
		c.JSON(http.StatusBadRequest, common.Error(common.InvalidParamCode, "无效的活动筛选条件"))
		return
	}
	rows, total, err := service.AdminCampaigns(c.Request.Context(), f)
	if err != nil {
		common.DefaultErrorHandler(c, err)
		return
	}
	c.JSON(http.StatusOK, common.SuccessPaginated(rows, total, f.Page, f.PageSize))
}

// AdminDetail 返回单场活动的证据、路径和价格。
// @Summary 查询优惠活动管理详情
// @Tags deals
// @Produce json
// @Security BearerAuth
// @Param id path int true "活动 ID"
// @Success 200 {object} common.APIResponse[response.AdminDetail]
// @Failure 400,401,403,404,500 {object} common.APIResponse[any]
// @Router /admin/deals/campaigns/{id} [get]
func AdminDetail(c *gin.Context) {
	id := c.Param("id")
	if n, err := strconv.ParseUint(id, 10, 63); err != nil || n == 0 {
		c.JSON(http.StatusBadRequest, common.Error(common.InvalidParamCode, "无效的活动编号"))
		return
	}
	detail, err := service.AdminDetail(c.Request.Context(), id)
	if err != nil {
		common.DefaultErrorHandler(c, err)
		return
	}
	if detail == nil {
		c.JSON(http.StatusNotFound, common.Error(common.InvalidParamCode, "活动不存在"))
		return
	}
	c.JSON(http.StatusOK, common.Success(detail))
}

// MCPHealth 检查两个远端 MCP 是否提供所需工具。
// @Summary 检查优惠 Agent 的 MCP 连接
// @Tags deals
// @Produce json
// @Security BearerAuth
// @Success 200 {object} common.APIResponse[map[string]string]
// @Failure 401,403,503 {object} common.APIResponse[any]
// @Router /admin/deals/mcp-health [get]
func MCPHealth(c *gin.Context) {
	// 任务服务不可达时返回 503；各 MCP 自身的认证、工具缺失等状态在成功响应中区分。
	status, err := service.MCPHealth(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, common.Error(common.InternalErrorCode, "任务服务未启用或不可用"))
		return
	}
	c.JSON(http.StatusOK, common.Success(status))
}

// Tasks 查询优惠任务及脱敏执行记录。
// @Summary 查询最近 100 个优惠 Agent 任务
// @Description 返回执行状态、心跳、用量汇总、逐项校验及事件时间线。
// @Tags deals
// @Produce json
// @Security BearerAuth
// @Success 200 {object} common.APIResponse[[]model.AgentTask]
// @Failure 401,403,500 {object} common.APIResponse[any]
// @Router /admin/deals/tasks [get]
func Tasks(c *gin.Context) {
	// 任务列表走不加载 Payload 的查询，避免原始候选和内联图片进入管理响应。
	tasks, err := service.AdminTasks(c.Request.Context())
	if err != nil {
		common.DefaultErrorHandler(c, err)
		return
	}
	c.JSON(http.StatusOK, common.Success(tasks))
}

// Manage 执行单次管理操作，操作者从登录凭据获取。
// @Summary 管理活动、商家或采集来源
// @Description 活动使用 id，商家和来源使用 key。profile 更新完整商家资料，merge 将 key 合并到 target。collect 和 check 由调度器异步执行。cancel 和 retry 使用任务 ID 作为 key。reasoning 的 key 为 default、none、minimal、low、medium、high、xhigh 或 max。
// @Tags deals
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param body body request.Manage true "管理操作"
// @Success 200 {object} common.APIResponse[bool]
// @Failure 400,401,403 {object} common.APIResponse[any]
// @Router /admin/deals [post]
func Manage(c *gin.Context) {
	// 审计操作者取自登录中间件，不能由请求体指定。各 action 的状态校验交给服务层。
	var r request.Manage
	if err := c.ShouldBindJSON(&r); err != nil || service.Manage(c.Request.Context(), c.GetInt64("user_id"), r) != nil {
		c.JSON(http.StatusBadRequest, common.Error(common.InvalidParamCode, "操作失败，请检查参数和活动状态"))
		return
	}
	c.JSON(http.StatusOK, common.Success(true))
}

// ImportSources 整份校验后替换来源清单，限制上传大小且不保存客户端文件名。
// @Summary 上传 sources.json
// @Description 全量替换人工配置；保留历史活动、商家注册表和启停开关。文件最大 1 MiB。
// @Tags deals
// @Accept mpfd
// @Produce json
// @Security BearerAuth
// @Param file formData file true "包含 sources 数组的 JSON 文件，兼容旧商家清单"
// @Success 200 {object} common.APIResponse[bool]
// @Failure 400,401,403,413,500 {object} common.APIResponse[any]
// @Router /admin/deals/sources [post]
func ImportSources(c *gin.Context) {
	const limit = 1 << 20
	// 总请求额外预留 16 KiB 给 multipart 边界和头部，文件本身仍限制为 1 MiB。
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, limit+(16<<10))
	file, header, err := c.Request.FormFile("file")
	if err == nil {
		defer file.Close()
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) || (header != nil && header.Size > limit) {
		c.JSON(http.StatusRequestEntityTooLarge, common.Error(common.LimitExceededCode, "来源文件不能超过 1 MiB"))
		return
	}
	if err != nil {
		c.JSON(http.StatusBadRequest, common.Error(common.InvalidParamCode, "请选择 sources.json 文件"))
		return
	}
	raw, err := io.ReadAll(file)
	if err != nil {
		c.JSON(http.StatusBadRequest, common.Error(common.InvalidParamCode, "无法读取来源文件"))
		return
	}
	// 清单校验或域名归属冲突可反馈给管理员；存储层错误只记录在服务端。
	if err := service.ImportSources(c.Request.Context(), c.GetInt64("user_id"), raw); err != nil {
		var invalid *common.InvalidParamError
		if errors.As(err, &invalid) {
			c.JSON(http.StatusBadRequest, common.Error(common.InvalidParamCode, invalid.Error()))
			return
		}
		log.Printf("deals import: %v", err)
		c.JSON(http.StatusInternalServerError, common.Error(common.InternalErrorCode, "保存来源失败"))
		return
	}
	c.JSON(http.StatusOK, common.Success(true))
}

// ExportSources 下载可重新导入的清单，不包含凭据或任务运行状态。
// @Summary 导出 sources.json
// @Description 直接下载仅含 sources 的 JSON 文件，不含商家档案、邮箱凭据、模型令牌和任务状态。
// @Tags deals
// @Produce json
// @Security BearerAuth
// @Success 200 {object} service.Settings
// @Failure 401,403,503 {object} common.APIResponse[any]
// @Router /admin/deals/sources [get]
func ExportSources(c *gin.Context) {
	// 导出的是当前整份清单，不能从 Vendor 注册表反推，否则会混入独立登记的商家。
	settings, err := service.ExportSources()
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, common.Error(common.InternalErrorCode, "deals store unavailable"))
		return
	}
	c.Header("Cache-Control", "no-store")
	c.Header("Content-Disposition", `attachment; filename="sources.json"`)
	c.IndentedJSON(http.StatusOK, settings)
}
