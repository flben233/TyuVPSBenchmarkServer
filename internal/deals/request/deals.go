// Package request 定义优惠查询与管理请求的参数约束。
package request

// ListDealsRequest 公开活动分页和可选筛选条件。
type ListDealsRequest struct {
	Keyword       string `form:"q" binding:"max=120"`                                                                     // 商家或活动关键词
	Region        string `form:"region" binding:"max=120"`                                                                // 可用机房或区域
	BillingMonths *int   `form:"billing_months" binding:"omitempty,gte=0,lte=120"`                                        // 首期月数，未提供时为空
	Source        string `form:"source" binding:"omitempty,oneof=website telegram merchant_forum community email manual"` // 来源类型
	GroupBy       string `form:"group_by" binding:"omitempty,oneof=merchant"`                                             // merchant 按商家分页，返回每家最新两条活动
	MerchantID    string `form:"merchant_id" binding:"max=255"`                                                           // 展开商家时按注册标识查询活动
	Page          int    `form:"page" binding:"gte=1,lte=100000"`                                                         // 从 1 开始的页码
	PageSize      int    `form:"page_size" binding:"gte=1,lte=50"`                                                        // 每页活动数，按商家分组时为商家数
}
