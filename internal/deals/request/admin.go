package request

import "VPSBenchmarkBackend/internal/deals/model"

// AdminFilter 按活动筛选所有状态，来源按任一套餐的证据匹配。
type AdminFilter struct {
	Keyword  string `form:"q" binding:"max=120"`                                                                     // 商家或活动名称
	State    string `form:"state" binding:"omitempty,oneof=active hidden stock ended stopped removed"`               // 追踪状态
	Source   string `form:"source" binding:"omitempty,oneof=website telegram merchant_forum community email manual"` // 证据类别
	Page     int    `form:"page" binding:"gte=1,lte=100000"`                                                         // 从 1 开始
	PageSize int    `form:"page_size" binding:"gte=1,lte=50"`                                                        // 每页活动数
}

// Manage 一次后台操作，按 action 选择目标和可修改字段。
type Manage struct {
	Action        string               `json:"action" binding:"required,oneof=remove restore check edit create promote register vendor profile merge source collect cancel retry reasoning consolidate"` // 操作类型
	Duplicates    map[uint]uint        `json:"duplicates,omitempty" binding:"max=500"`                                                                                                                   // 重复套餐 ID 到保留套餐 ID
	Revisions     map[uint]uint        `json:"revisions,omitempty" binding:"max=501"`                                                                                                                    // 参与归并的活动版本
	Apply         bool                 `json:"apply,omitempty"`                                                                                                                                          // 归并默认只校验方案
	Target        string               `json:"target,omitempty" binding:"max=160"`                                                                                                                       // 合并时保留的商家 ID
	Hosts         []string             `json:"hosts,omitempty" binding:"max=64"`                                                                                                                         // 确认的附加域名
	Aliases       []string             `json:"aliases,omitempty" binding:"max=64"`                                                                                                                       // 商家别名
	ForumAccounts map[string][]string  `json:"forum_accounts,omitempty" binding:"max=64"`                                                                                                                // 已确认的官方账号
	Affiliate     *model.AffiliateRule `json:"affiliate,omitempty"`                                                                                                                                      // 原始 AFF 链接和自然语言规则
	ProductParams []string             `json:"product_params,omitempty" binding:"max=32"`                                                                                                                // 商品标识参数
	PublicParams  []string             `json:"public_params,omitempty" binding:"max=32"`                                                                                                                 // 公开结算参数
	ID            uint                 `json:"id"`                                                                                                                                                       // 活动 ID
	Key           string               `json:"key" binding:"max=160"`                                                                                                                                    // 商家、来源、任务 ID，或 reasoning 操作的思考强度
	Title         string               `json:"title" binding:"max=160"`                                                                                                                                  // 活动或条目标题
	Host          string               `json:"host" binding:"max=255"`                                                                                                                                   // 注册官网域名
	Merchant      string               `json:"merchant" binding:"max=160"`                                                                                                                               // 商家名称
	Conditions    string               `json:"conditions" binding:"max=400"`                                                                                                                             // 适用条件和限制
	Coupon        string               `json:"coupon" binding:"max=80"`                                                                                                                                  // 优惠码
	URL           string               `json:"url" binding:"max=4096"`                                                                                                                                   // 公开来源链接
	Disabled      bool                 `json:"disabled"`                                                                                                                                                 // 是否暂停该目标
}
