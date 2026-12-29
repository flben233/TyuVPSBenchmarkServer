// Package response 定义公开优惠和后台概览的返回结构。
package response

import (
	"time"

	"VPSBenchmarkBackend/internal/deals/model"
	reports "VPSBenchmarkBackend/internal/report/model"
)

// Deal 一条公开活动及其报价和证据。
type Deal struct {
	model.OfferTerms                        // 套餐及结算条款
	ID               uint                   `json:"id"`                       // 记录标识
	Merchant         string                 `json:"merchant"`                 // 商家名称
	MerchantID       string                 `json:"merchant_id"`              // 商家注册标识
	MerchantTotal    int64                  `json:"merchant_total,omitempty"` // 商家分组下符合筛选条件的活动数
	MerchantHost     string                 `json:"merchant_host,omitempty"`  // 商家主页地址标识
	ReportCount      int                    `json:"report_count,omitempty"`   // 商家实测篇数
	Reports          []reports.ReportLink   `json:"reports,omitempty"`        // 仅详情附带同商家近期报告
	State            string                 `json:"state"`                    // 活动状态
	ExpiresAt        *time.Time             `json:"expires_at,omitempty"`     // 明确的截止时间
	VerifiedAt       *time.Time             `json:"verified_at,omitempty"`    // 最近核验时间
	Verification     string                 `json:"verification"`             // 对外核验状态
	UpdatedAt        time.Time              `json:"updated_at"`               // 最近更新时间
	Affiliate        bool                   `json:"affiliate"`                // 购买链接是否使用推广规则
	Sources          []model.SourceEvidence `json:"sources"`                  // 关联来源列表
	Title            string                 `json:"title"`                    // 活动或条目标题
	Method           string                 `json:"method,omitempty"`         // 核验方式
	FirstSeen        time.Time              `json:"first_seen"`               // 首次发现时间
	Options          []Option               `json:"options"`                  // 活动下的套餐明细
}

// Option 活动下可单独追踪库存和价格的明细。
type Option struct {
	model.OfferTerms                    // 套餐及结算条款
	ID               uint               `json:"id"`                // 记录标识
	Availability     string             `json:"availability"`      // 当前库存或失效状态
	Affiliate        bool               `json:"affiliate"`         // 购买链接是否使用推广规则
	History          []model.PricePoint `json:"history,omitempty"` // 同口径的历史价格
}

// SourceStatus 将生效配置版本与轮询状态关联。
type SourceStatus struct {
	ID      string               `json:"id"`      // 记录标识
	Name    string               `json:"name"`    // 展示名称
	Version string               `json:"version"` // 当前来源配置的短指纹
	Pending int64                `json:"pending"` // 待处理候选数量
	State   model.SourceProgress `json:"state"`   // 轮询和用量状态
}

// AdminOverview 管理界面需要的商家统计、来源及审计数据。
type AdminOverview struct {
	ReasoningEffort string                `json:"reasoning_effort"` // Agent 思考强度，default 表示跟随部署设置
	Enabled         bool                  `json:"enabled"`          // 自动任务总开关
	Merchants       []model.VendorSummary `json:"merchants"`        // 商家及追踪计数
	Sources         []SourceStatus        `json:"sources"`          // 关联来源列表
	Audit           []model.Audit         `json:"audit"`            // 近期管理操作
}

// AdminDetail 仅展开活动时读取套餐、比价和访问记录。
type AdminDetail struct {
	Deal             // 活动详情
	Paths [][]string `json:"paths"` // 本活动证据的访问路径
}
