package model

import "time"

// Document 表示 Go 采集的原文或 Python 记录的工具快照。模型返回的报价必须能在对应快照中核验。
type Document struct {
	URL         string            `json:"url"`                    // 网页地址或仅内部使用的 email: 定位符
	Text        string            `json:"text"`                   // 清洗后的正文
	Links       []string          `json:"links"`                  // 正文中可追溯的链接
	Official    bool              `json:"official"`               // 是否来自登记的官网
	PublishedAt *time.Time        `json:"published_at,omitempty"` // 原文发布时间
	Images      []string          `json:"images,omitempty"`       // 图片链接或内联图片快照
	Labels      map[string]string `json:"labels,omitempty"`       // 链接对应的可见文字
	Parent      string            `json:"parent,omitempty"`       // 上一跳证据地址
	View        string            `json:"view,omitempty"`         // 浏览器视图或图片位置
	ID          string            `json:"id,omitempty"`           // 执行器在任务内分配的快照标识
	TaskID      string            `json:"task_id,omitempty"`      // 快照所属任务，不能跨任务引用
	Tool        string            `json:"tool,omitempty"`         // 实际产生快照的原生工具
	CapturedAt  *time.Time        `json:"captured_at,omitempty"`  // 实际读取时间

}

// Candidate 一个来源条目的当前版本、处理进度和重试状态。
// Key 在正文变化后保持不变。Hash != ProcessedHash 表示仍有工作，能否入队还取决于
// 上新截止时间、RetryAfter 和 TaskClaim。官网按抓取内容哈希生成新版本。
type Candidate struct {
	Key           string    `gorm:"primaryKey"` // 业务去重键
	SourceID      string    `gorm:"index"`      // 所属采集源 ID
	ItemID        string    // 来源内稳定条目标识
	FeedURL       *string   `gorm:"uniqueIndex"` // RSS 规范原帖地址；其他来源为空
	Title         string    // 活动或条目标题
	Author        string    // 原文发布账号
	PublishedAt   time.Time // 原文发布时间
	Document      Document  `gorm:"serializer:json;type:text"` // 本次采集的原文快照
	PreviewHash   string    // 下钻和下载图片前的摘要指纹
	Hash          string    // 当前交给模型的内容版本
	ProcessedHash string    // 已完成处理的内容版本
	CollectedAt   time.Time `gorm:"index"` // 内容发生实质变化的时间
	ImagesReadAt  time.Time // 最近一次成功获取快照，与内容发生变化的时间分开
	RetryAfter    time.Time // 最早重试时间
	RetryFailures int       `gorm:"not null;default:0"`           // 同一版本连续失败次数
	RetryMode     string    `gorm:"not null;default:''" json:"-"` // 失败批次拆单或暂停自动重试
}

// 参数错误先拆单定位；单条仍被拒收则等待输入更新或人工重试。
const (
	RetrySingle  = "single"
	RetryBlocked = "blocked"
)

/*
TableName
@Description 指定 Candidate 对应的 SQLite 表名。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Return table string 数据库表名
*/
func (Candidate) TableName() string { return "deals_candidates" }

// SourceProgress 独立于清单保存的来源开关、进度和健康指标。
// 多条链路会并发更新同一行：采集写游标，对账写用量，管理员写开关，更新时应只写各自负责的列。
type SourceProgress struct {
	SourceID      string     `gorm:"primaryKey"` // 所属采集源 ID
	Cursor        string     // 上次成功采集的位置
	NextPoll      time.Time  // 下次轮询时间
	Disabled      bool       // 是否暂停该目标
	Failures      int        // 连续采集失败次数
	EmptyPolls    int        // 连续未发现条目的次数
	Problem       string     // 当前需要排查的问题
	LastSuccess   *time.Time // 最近采集成功时间
	LastDiscovery *time.Time // 最近发布优惠时间
	LastAlert     *time.Time // 最近故障告警时间
	Calls         int64      // 模型调用总数
	Tokens        int64      // 已消耗的模型 token
	ExtractCalls  int64      // 提取调用次数
	ReviewCalls   int64      // 复查调用次数
	ModelErrors   int64      // 模型调用失败次数
}

/*
TableName
@Description 指定 SourceProgress 对应的 SQLite 表名。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Return table string 数据库表名
*/
func (SourceProgress) TableName() string { return "deals_source_progress" }

// OfferTerms 套餐报价或无需指定套餐的通用活动条款。
type OfferTerms struct {
	Plan            string `json:"plan"`                       // 套餐名称
	SKU             string `json:"sku,omitempty"`              // 商家标注的商品编号
	Region          string `json:"region,omitempty"`           // 可用机房或区域
	Configuration   string `json:"configuration,omitempty"`    // 套餐资源配置
	Price           string `json:"price"`                      // 首期实付金额
	Currency        string `json:"currency"`                   // 实付币种
	BillingMonths   *int   `json:"billing_months"`             // 首期月数，未提供时为空
	RenewalPrice    string `json:"renewal_price,omitempty"`    // 续费金额
	RenewalCurrency string `json:"renewal_currency,omitempty"` // 续费币种
	RenewalMonths   *int   `json:"renewal_months,omitempty"`   // 续费周期月数
	Coupon          string `json:"coupon,omitempty"`           // 优惠码
	Conditions      string `json:"conditions,omitempty"`       // 适用条件和限制
	Eligibility     string `json:"eligibility,omitempty"`      // 适用人群
	PurchaseURL     string `json:"purchase_url,omitempty"`     // 对应套餐的购买链接
}

// Offer 归属于单个活动的报价明细。
// 商品参数、SKU 或独立商品地址用于识别商品；地区、周期等结算条件区分套餐。实际价格变化由 PricePoint 记录。
type Offer struct {
	ID               uint       // 记录标识
	CampaignID       uint       `gorm:"index"`       // 所属活动 ID
	Key              string     `gorm:"uniqueIndex"` // 业务去重键
	PlanKey          string     `gorm:"index"`       // 活动内同款套餐的匹配键
	ProductID        string     // 购买链接中的商品标识
	MerchantID       string     // 商家注册标识
	Merchant         string     // 商家名称
	Terms            OfferTerms `gorm:"embedded"` // 价格与结算条款
	AffiliateURL     string     // 上新时模型生成的推广地址，原链接保留在 Terms
	AffiliateVersion string     // 生成时的商家规则摘要，配置变化即回退直链
	ExpiresAt        *time.Time // 明确的截止时间
	Availability     string     // 当前库存或失效状态
	VerifiedAt       *time.Time // 最近核验时间
	EvidenceRank     int        // 覆盖优先级：社区 1、官方账号或邮件 2、官网 3、人工 4
	OffersSeenAt     time.Time  // 当前条款的证据时间
	ChangedAt        time.Time  `gorm:"index"` // 最近一次明细变更时间
}

/*
TableName
@Description 指定 Offer 对应的 SQLite 表名。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Return table string 数据库表名
*/
func (Offer) TableName() string { return "deals_offers" }

// SourceEvidence 将报价与可追溯的原文片段关联。
// 复合主键允许同一套餐引用多个来源，也允许同一页面为多个套餐作证。DealID 指向 Offer.ID。
type SourceEvidence struct {
	DealID       uint      `gorm:"primaryKey" json:"-"`       // 对应报价明细 ID
	Key          string    `gorm:"primaryKey;index" json:"-"` // 业务去重键
	Kind         string    `gorm:"index" json:"kind"`         // 来源类别
	Name         string    `json:"name"`                      // 展示名称
	URL          string    `json:"url"`                       // 公开来源链接
	Author       string    `json:"author,omitempty"`          // 原文发布账号
	Quote        string    `json:"quote,omitempty"`           // 支撑结论的原文摘录
	SeenAt       time.Time `json:"seen_at"`                   // 取得证据的时间
	DocumentHash string    `json:"-"`                         // 证据快照指纹
	SourceID     string    `json:"-"`                         // 所属采集源 ID
	Path         []string  `gorm:"serializer:json" json:"-"`  // 跟进到当前证据的上游链接
	View         string    `json:"view,omitempty"`            // 浏览器视图或图片位置
}

/*
TableName
@Description 指定 SourceEvidence 对应的 SQLite 表名。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Return table string 数据库表名
*/
func (SourceEvidence) TableName() string { return "deals_evidence" }

// OfferWithEvidence 一次发布需要共同提交的报价及其证据。
type OfferWithEvidence struct {
	Record      Offer            // 待写入的套餐明细
	Evidence    SourceEvidence   // 主要来源证据
	CampaignKey string           // 跨源归并活动的业务键
	Title       string           // 活动或条目标题
	Edition     string           // 生成活动键所用的期次
	Unchanged   bool             // 已核对原套餐，仅追加来源证据
	Host        string           // 注册官网域名
	Discovered  string           // 仅在原文出现的商品主机
	Previous    []OfferKeys      // 合并商家前的活动及套餐键
	Additional  []SourceEvidence // 补充证据列表
	CheckURLs   []string         // 模型建议用于复查指纹监控的商家页面链接
}

// OfferKeys 保留商家合并前的去重依据，不要求重写历史记录的主键。
type OfferKeys struct {
	Campaign string // 旧活动键
	Offer    string // 旧套餐键
	Plan     string // 旧名称键
}

/*
IsInactive
@Description 判断报价是否已售罄或失效，避免将其记为可买价格。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param availability string 当前明细的可用状态
@Return inactive bool 是否不可购买
*/
func IsInactive(availability string) bool {
	return availability == "sold_out" || availability == "expired"
}
