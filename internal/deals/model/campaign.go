// Package model 定义优惠活动的持久化实体及领域状态。
package model

import (
	"encoding/json"
	"golang.org/x/net/publicsuffix"
	"strings"
	"time"
)

/*
SiteRoot
@Description 以公共后缀表确定商家注册域，区分多级后缀和公共托管租户。
@Create OpenCode 2026-12-15
@Param host string 主机名
@Return root string 可注册域名
*/
func SiteRoot(host string) string {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	root, err := publicsuffix.EffectiveTLDPlusOne(host)
	if err != nil {
		return host
	}
	return root
}

// 前三种状态仍参与复查，只有 Active 可进入公开列表。后三种是自动追踪终态。
const (
	Active        = "active"
	Hidden        = "hidden"
	Stock         = "stock"
	Ended         = "ended"
	Stopped       = "stopped"
	Removed       = "removed"
	TrackingLimit = 30 * 24 * time.Hour
)

// Campaign 同一商家、活动、期次与优惠码下的追踪单元。
// FirstSeen 用于公开列表排序，Changed 用于管理列表排序，Confirmed 用于计算失联期限，Verified 才是对外标记已核验的依据。
// 例如首次收到社区分享时就有 Confirmed，但在拿到官网或验券证据前 Verified 可以为空。
type Campaign struct {
	ID             uint       // 记录标识
	Key            string     `gorm:"uniqueIndex" json:"-"` // 业务去重键
	MerchantID     string     `gorm:"index"`                // 商家注册标识
	Merchant       string     // 商家名称
	MerchantTotal  int64      `gorm:"->;-:migration" json:"-"` // 仅分组查询回填，非持久化字段
	Title          string     // 活动或条目标题
	Edition        string     // 活动期次；旧记录为空时仍以原业务键为准
	State          string     `gorm:"index"` // 当前追踪状态
	Reason         string     // 状态变更或核验原因
	FirstSeen      time.Time  // 首次发现时间
	Changed        time.Time  `gorm:"index"` // 最近一次活动变化时间
	Confirmed      time.Time  // 计算隐藏和停追期限的基准时间
	Checked        *time.Time // 最近一次复查时间
	Verified       *time.Time // 最近取得有效核验证据的时间
	Method         string     // 核验方式
	NextCheck      time.Time  `gorm:"index"`                        // 下次复查时间
	ReviewFailures int        `gorm:"not null;default:0" json:"-"`  // 连续未能核验次数，成功后清零
	RetryMode      string     `gorm:"not null;default:''" json:"-"` // 复查拆单或暂停自动重试
	ExpiresAt      *time.Time // 明确的截止时间
	Revision       uint       // 拒绝过期复查结果的乐观锁版本
	TrackStock     bool       // 是否仍需追踪补货
	MergedInto     uint       `json:"-"`                                  // 仅管理员归并后的空活动保留目标 ID
	CheckURLs      []string   `gorm:"serializer:json;type:text" json:"-"` // 复查指纹监控链接，仅公开 HTTPS 商家页面
	ReviewHash     string     `gorm:"not null;default:''" json:"-"`       // CheckURLs 最近一次核验时的内容指纹
	LastAIReview   *time.Time `json:"-"`                                  // 最近一次由 AI 完成核验的时间
}

/*
TableName
@Description 指定 Campaign 对应的 SQLite 表名。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Return table string 数据库表名
*/
func (Campaign) TableName() string { return "deals_campaigns" }

/*
Terminal
@Description 判断活动是否已结束、停追或人工下架。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Return terminal bool 是否停止自动追踪
*/
func (c Campaign) Terminal() bool {
	// 暂时隐藏或全售罄都可能恢复，不能因为当前不展示就停止复查。
	return c.State == Ended || c.State == Stopped || c.State == Removed
}

// PricePoint 同一可比口径下首次发现或价格变化的记录。
type PricePoint struct {
	ID         uint      `json:"-"`                 // 记录标识
	OfferID    uint      `gorm:"index" json:"-"`    // 套餐明细 ID
	CampaignID uint      `json:"campaign_id"`       // 所属活动 ID
	Comparison string    `gorm:"index" json:"-"`    // 同配置、地区、币种、周期及条件的可比键
	At         time.Time `json:"at"`                // 记录时间
	Price      string    `json:"price"`             // 首期实付金额
	Renewal    string    `json:"renewal,omitempty"` // 续费金额
	Method     string    `json:"method"`            // 核验方式
	Source     string    `json:"source"`            // 来源类型
}

/*
TableName
@Description 指定 PricePoint 对应的 SQLite 表名。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Return table string 数据库表名
*/
func (PricePoint) TableName() string { return "deals_prices" }

// AffiliateRule 商家提供的推广原链和自然语言转换说明。
type AffiliateRule struct {
	URL  string `json:"url"`  // 推广入口
	Rule string `json:"rule"` // 替换规则
}

/*
UnmarshalJSON
@Description 只在读取旧档案时把历史样例转换成模型指令。
@Create OpenCode 2026-12-15
@Param data []byte 新规则或旧版推广样例
@Return err error JSON 读取错误
*/
func (a *AffiliateRule) UnmarshalJSON(data []byte) error {
	var fields struct {
		URL     string `json:"url"`             // 原始推广链接
		Rule    string `json:"rule"`            // 替换说明
		Product string `json:"example_product"` // 历史原链
		Result  string `json:"example_result"`  // 历史样例结果
	}
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	a.URL, a.Rule = fields.URL, fields.Rule
	if a.URL == "" && fields.Result != "" && fields.Product != "" {
		a.URL = fields.Result
		a.Rule = "按样例将商品直链 " + fields.Product + " 转为对应推广链接，保留当前商品和结算参数。"
	}
	return nil
}

// Vendor 人工或 AI 登记的商家。只有管理员确认的域名和一手来源可以赋予官方证据等级。
type Vendor struct {
	ID            string              `gorm:"primaryKey"` // 记录标识
	Name          string              // 展示名称
	Host          string              `gorm:"uniqueIndex"` // 注册官网域名
	Manual        bool                // 人工维护的商家不参与自动清理
	Disabled      bool                // 是否暂停该目标
	Hosts         []string            `gorm:"serializer:json;type:text"`          // 额外确认的域名
	Discovered    []string            `gorm:"serializer:json;type:text"`          // 新观察到的商品域名
	Aliases       []string            `gorm:"serializer:json;type:text"`          // 展示名别名
	ForumAccounts map[string][]string `gorm:"serializer:json;type:text"`          // 已确认的论坛账号
	Affiliate     *AffiliateRule      `gorm:"serializer:json;type:text"`          // 管理员确认的推广规则
	ProductParams []string            `gorm:"serializer:json;type:text"`          // 公开商品参数
	PublicParams  []string            `gorm:"serializer:json;type:text"`          // 公开结算参数
	PreviousIDs   []string            `gorm:"serializer:json;type:text" json:"-"` // 合并前商家 ID
	Sources       []string            `gorm:"serializer:json;type:text"`          // 当前清单明确绑定的一手来源
	Managed       bool                `json:"-"`                                  // 后台已编辑，旧清单不得覆盖
}

/*
TableName
@Description 指定 Vendor 对应的 SQLite 表名。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Return table string 数据库表名
*/
func (Vendor) TableName() string { return "deals_vendors" }

// VendorSummary 后台商家资料及跨所有分页的追踪数量。
type VendorSummary struct {
	Vendor       // 商家资料
	Tracking int // 仍在追踪的活动数
	Stock    int // 追踪库存的活动数
}

// Audit 后台操作的可追溯摘要。
type Audit struct {
	ID        uint      // 记录标识
	Actor     int64     // 执行操作的管理员 ID
	Action    string    // 操作类型
	Target    string    // 被操作的活动、商家或来源
	Detail    string    // 操作摘要
	CreatedAt time.Time // 操作时间
}

/*
TableName
@Description 指定 Audit 对应的 SQLite 表名。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Return table string 数据库表名
*/
func (Audit) TableName() string { return "deals_admin_log" }

// Schedule 上新截止点或当日模型预算计数。
type Schedule struct {
	ID     string    `gorm:"primaryKey"` // 记录标识
	Cutoff time.Time // 本轮可处理的候选截止时间
	Tokens int64     // 已消耗的模型 token
}

/*
TableName
@Description 指定 Schedule 对应的 SQLite 表名。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Return table string 数据库表名
*/
func (Schedule) TableName() string { return "deals_schedule" }

// SourceRegistry 的 ID=1 只保存来源清单；商家资料由 Vendor 独立持久化。
// 来源开关和用量保存在 SourceProgress；删除或变更采集规则时单独重置对应游标和候选。
type SourceRegistry struct {
	VendorsMigrated bool      `gorm:"not null;default:false"` // 已完成历史商家关联
	ReasoningEffort string    // 独立于来源清单的 Agent 思考强度，空值沿用部署配置
	ID              uint      `gorm:"primaryKey"`         // 记录标识
	Content         string    `gorm:"type:text;not null"` // 校验后的完整清单 JSON
	UpdatedAt       time.Time // 最近更新时间
}

/*
TableName
@Description 指定 SourceRegistry 对应的 SQLite 表名。
@Create OpenCode 2026-12-12 20:11:26
@Return table string 数据库表名
*/
func (SourceRegistry) TableName() string { return "deals_source_registry" }
