package request

import "VPSBenchmarkBackend/internal/deals/model"

// Manage 一次后台操作，按 action 选择目标和可修改字段。
type Manage struct {
	Action        string               `json:"action" binding:"required,oneof=remove restore check edit create promote register vendor profile merge source collect cancel retry reasoning"` // 操作类型
	Target        string               `json:"target,omitempty" binding:"max=160"`                                                                                                           // 合并时保留的商家 ID
	Hosts         []string             `json:"hosts,omitempty" binding:"max=64"`                                                                                                             // 确认的附加域名
	Aliases       []string             `json:"aliases,omitempty" binding:"max=64"`                                                                                                           // 商家别名
	ForumAccounts map[string][]string  `json:"forum_accounts,omitempty" binding:"max=64"`                                                                                                    // 已确认的官方账号
	Affiliate     *model.AffiliateRule `json:"affiliate,omitempty"`                                                                                                                          // 管理员确认的推广样例
	ProductParams []string             `json:"product_params,omitempty" binding:"max=32"`                                                                                                    // 商品标识参数
	PublicParams  []string             `json:"public_params,omitempty" binding:"max=32"`                                                                                                     // 公开结算参数
	ID            uint                 `json:"id"`                                                                                                                                           // 活动 ID
	Key           string               `json:"key" binding:"max=160"`                                                                                                                        // 商家、来源、任务 ID，或 reasoning 操作的思考强度
	Title         string               `json:"title" binding:"max=160"`                                                                                                                      // 活动或条目标题
	Host          string               `json:"host" binding:"max=255"`                                                                                                                       // 注册官网域名
	Merchant      string               `json:"merchant" binding:"max=160"`                                                                                                                   // 商家名称
	Conditions    string               `json:"conditions" binding:"max=400"`                                                                                                                 // 适用条件和限制
	Coupon        string               `json:"coupon" binding:"max=80"`                                                                                                                      // 优惠码
	URL           string               `json:"url" binding:"max=4096"`                                                                                                                       // 公开来源链接
	Disabled      bool                 `json:"disabled"`                                                                                                                                     // 是否暂停该目标
}
