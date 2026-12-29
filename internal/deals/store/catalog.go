package store

import (
	"context"
	"net/url"
	"slices"
	"time"

	"VPSBenchmarkBackend/internal/deals/model"
	"gorm.io/gorm"
)

// CatalogPage 是一次商家活动或单场套餐查询的快照。
type CatalogPage struct {
	Domain    string            `json:"domain"`              // 注册域
	Latest    uint              `json:"latest"`              // 查询时该商家的最新活动编号
	Campaigns []catalogCampaign `json:"campaigns"`           // 当前页
	Next      int               `json:"next_page,omitempty"` // 后续页
}

// catalogCampaign 只提供身份判断所需字段。
type catalogCampaign struct {
	ID        uint            `json:"campaign_id"`                // 活动编号
	Revision  uint            `json:"revision"`                   // 用于检测并发修改
	Title     string          `json:"title"`                      // 展示名
	Edition   string          `json:"edition,omitempty"`          // 活动期次
	State     string          `json:"state"`                      // 追踪状态
	FirstSeen time.Time       `json:"first_seen"`                 // 首次收录
	ExpiresAt *time.Time      `json:"expires_at,omitempty"`       // 明确截止时间
	Sources   []string        `json:"sources,omitempty" gorm:"-"` // 公开证据地址
	Count     int             `json:"option_count" gorm:"-"`      // 明细总数
	Options   []catalogOption `json:"options" gorm:"-"`           // 样例或明细页
}

// catalogOption 不包含推广配置、作者和证据正文。
type catalogOption struct {
	ID               uint   `json:"offer_id"`     // 可引用的套餐编号
	Availability     string `json:"availability"` // 上次库存
	model.OfferTerms        // 结算条款
}

/*
LatestCampaign
@Description 读取商家最新活动编号，用于检测查询之后的并发发布。
@Create OpenCode 2026-12-15
@Param ctx context.Context 调用上下文
@Param merchant string 商家标识
@Return latest uint 最新活动编号
@Return err error 读取错误
*/
func (s *Store) LatestCampaign(ctx context.Context, merchant string) (latest uint, err error) {
	err = s.db.WithContext(ctx).Model(&model.Campaign{}).Where("merchant_id = ?", merchant).Select("COALESCE(MAX(id),0)").Scan(&latest).Error
	return
}

/*
Catalog
@Description 在同一读事务中按已确认的商家域名分页读取活动、套餐和版本。
@Create OpenCode 2026-12-15
@Param ctx context.Context 调用上下文
@Param db *gorm.DB 业务库
@Param domain string 商家注册域
@Param fallback string 自动商家档案回收后仍可查询的历史标识
@Param id uint 非零时查单场详情
@Param page int 页码
@Param coupon string 可选券码
@Param source string 可选来源地址
@Return result CatalogPage 活动页或套餐页
@Return err error 读取错误
*/
func Catalog(ctx context.Context, db *gorm.DB, domain, fallback string, id uint, page int, coupon, source string) (result CatalogPage, err error) {
	const size = 20
	result = CatalogPage{Domain: domain, Campaigns: []catalogCampaign{}}
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// 仅读取确认过的域名；自动发现的未授权附加主机不能用于查询。
		var vendors []model.Vendor
		if err := tx.Select("id", "host", "hosts", "disabled").Order("id").Find(&vendors).Error; err != nil {
			return err
		}
		merchant := fallback
		for _, v := range vendors {
			if v.ID == fallback {
				merchant = ""
			}
			if model.SiteRoot(v.Host) == domain || slices.ContainsFunc(v.Hosts, func(h string) bool { return model.SiteRoot(h) == domain }) {
				if v.Disabled {
					return nil
				}
				merchant = v.ID
				break
			}
		}
		if merchant == "" {
			return nil
		}
		latest, err := (&Store{db: tx}).LatestCampaign(ctx, merchant)
		if err != nil {
			return err
		}
		result.Latest = latest
		q := tx.Model(&model.Campaign{}).Where("merchant_id = ?", merchant).
			Where("EXISTS (SELECT 1 FROM deals_offers WHERE campaign_id = deals_campaigns.id)")
		if id != 0 {
			q = q.Where("id = ?", id)
		} else {
			// 筛选先于分页，同一商家的终态活动排在可追踪活动之后。
			if coupon != "" {
				q = q.Where("id IN (?)", tx.Model(&model.Offer{}).Select("campaign_id").Where("merchant_id = ? AND coupon = ? COLLATE NOCASE", merchant, coupon))
			}
			if source != "" {
				q = q.Where("id IN (?)", tx.Model(&model.Offer{}).Select("campaign_id").Where("merchant_id = ? AND id IN (?)", merchant, tx.Model(&model.SourceEvidence{}).Select("deal_id").Where("kind <> 'email' AND url = ?", source)))
			}
			q = q.Order("state IN ('ended','stopped','removed'), id DESC").Offset((page - 1) * size).Limit(size + 1)
		}
		if err := q.Find(&result.Campaigns).Error; err != nil {
			return err
		}
		if len(result.Campaigns) > size {
			result.Next = page + 1
			result.Campaigns = result.Campaigns[:size]
		}
		// 摘要和详情共用投影；大活动只返回本页套餐，避免模型上下文膨胀。
		for i := range result.Campaigns {
			c := &result.Campaigns[i]
			opts := tx.Model(&model.Offer{}).Where("campaign_id = ?", c.ID)
			var count int64
			if err := opts.Session(&gorm.Session{}).Count(&count).Error; err != nil {
				return err
			}
			c.Count = int(count)
			var urls []string
			if err := tx.Model(&model.SourceEvidence{}).Where("kind <> 'email' AND deal_id IN (?)", opts.Session(&gorm.Session{}).Select("id")).Distinct("url").Limit(4).Pluck("url", &urls).Error; err != nil {
				return err
			}
			for _, raw := range urls {
				if u, err := url.Parse(raw); err == nil && u.Scheme == "https" && u.User == nil && u.Host != "" {
					c.Sources = append(c.Sources, "https://"+u.Host+u.EscapedPath())
				}
			}
			if id == 0 {
				opts = opts.Select("id", "availability", "plan", "price", "currency", "billing_months", "region", "coupon", "eligibility").Limit(3)
			} else {
				opts = opts.Offset((page - 1) * size).Limit(size)
				if c.Count > page*size {
					result.Next = page + 1
				}
			}
			if err := opts.Order("id").Find(&c.Options).Error; err != nil {
				return err
			}
		}
		return nil
	})
	return
}
