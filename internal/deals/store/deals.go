// Package store 管理优惠业务的 SQLite 事务和查询。
package store

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"time"

	"VPSBenchmarkBackend/internal/deals/model"
	"VPSBenchmarkBackend/internal/deals/request"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Store 优惠模块的数据访问入口及生命周期时长。
type Store struct {
	db                 *gorm.DB      // SQLite 数据库连接
	Recheck, HideAfter time.Duration // 复查间隔和暂时隐藏阈值
}

/*
Open
@Description 初始化优惠业务表并设置默认复查和隐藏间隔。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param db *gorm.DB 共用 SQLite 连接
@Return store *Store 优惠数据访问入口
@Return err error 失败原因，成功为 nil
@Modify description 建立清单表并移除旧报价转换流程。
@Modify description 初始化 Agent 任务及逐项占用表。
*/
func Open(db *gorm.DB) (*Store, error) {
	if err := db.AutoMigrate(&model.SourceRegistry{}, &model.Candidate{}, &model.SourceProgress{}, &model.Schedule{}, &model.Offer{}, &model.SourceEvidence{}, &model.Campaign{}, &model.PricePoint{}, &model.Vendor{}, &model.Audit{}, &model.AgentTask{}, &model.TaskClaim{}); err != nil {
		return nil, err
	}
	return &Store{db: db, Recheck: 6 * time.Hour, HideAfter: 7 * 24 * time.Hour}, nil
}

/*
Publish
@Description 在同一事务中认领候选版本并写入活动、明细和证据。已变更或已停用的候选不会发布。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param ctx context.Context 请求上下文和取消信号
@Param candidate model.Candidate 当前候选及其内容版本
@Param items []model.OfferWithEvidence 通过核验的报价与证据
@Return err error 失败原因，成功为 nil
*/
func (s *Store) Publish(ctx context.Context, candidate model.Candidate, items []model.OfferWithEvidence) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		disabled := tx.Model(&model.SourceProgress{}).Select("source_id").Where("disabled")
		claim := tx.Model(&model.Candidate{}).Where("key = ? AND hash = ? AND processed_hash <> ? AND source_id NOT IN (?)", candidate.Key, candidate.Hash, candidate.Hash, disabled).Updates(map[string]any{"processed_hash": candidate.Hash, "resume": nil})
		if claim.Error != nil || claim.RowsAffected == 0 {
			return claim.Error
		}
		for _, item := range items {
			if err := s.saveOffer(tx, item); err != nil {
				return err
			}
		}
		if len(items) > 0 {
			if err := tx.Model(&model.SourceProgress{}).Where("source_id = ?", candidate.SourceID).Update("last_discovery", items[0].Record.ChangedAt).Error; err != nil {
				return err
			}
			return cleanup(tx)
		}
		return nil
	})
}

/*
saveOffer
@Description 先按活动判重，再在活动内匹配套餐，避免同一商品跨期覆盖或复活已下架活动。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param tx *gorm.DB 当前数据库事务
@Param item model.OfferWithEvidence 待保存条目
@Return err error 失败原因，成功为 nil
*/
func (s *Store) saveOffer(tx *gorm.DB, item model.OfferWithEvidence) error {
	o := item.Record
	now := o.ChangedAt
	if o.MerchantID != "" {
		var vendor model.Vendor
		if err := tx.Where("id = ?", o.MerchantID).Limit(1).Find(&vendor).Error; err != nil {
			return err
		}
		if vendor.Disabled {
			return nil
		}
	}
	var c model.Campaign
	if err := tx.Where("key = ?", item.CampaignKey).Limit(1).Find(&c).Error; err != nil {
		return err
	}
	if c.ID == 0 {
		if o.Key == "" || o.Availability == "expired" || (o.ExpiresAt != nil && !o.ExpiresAt.After(now)) {
			return nil
		}
		c = model.Campaign{Key: item.CampaignKey, Title: item.Title, Merchant: o.Merchant, MerchantID: o.MerchantID, FirstSeen: now, Confirmed: now, Changed: now, State: model.Active, NextCheck: now.Add(s.Recheck)}
		if err := tx.Create(&c).Error; err != nil {
			return err
		}
	}
	if c.Terminal() {
		return nil
	}
	if c.Checked != nil && c.Verified != nil && o.OffersSeenAt.Before(*c.Verified) {
		return nil
	}
	if c.State == model.Stock && o.VerifiedAt == nil && !model.IsInactive(o.Availability) {
		return nil
	}
	if item.Host != "" {
		v := model.Vendor{ID: c.MerchantID, Name: c.Merchant, Host: item.Host}
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&v).Error; err != nil {
			return err
		}
	}
	o.CampaignID = c.ID
	var matches []model.Offer
	q := tx.Where("campaign_id = ?", c.ID)
	if o.Key == "" {
		q = q.Where("product_id = ?", o.ProductID)
		if o.Terms.Region != "" {
			q = q.Where("region = ?", o.Terms.Region)
		}
	} else {
		q = q.Where("key = ? OR (plan_key = ? AND (product_id = '' OR product_id = ? OR ? = ''))", o.Key, o.PlanKey, o.ProductID, o.ProductID)
	}
	if err := q.Limit(2).Find(&matches).Error; err != nil {
		return err
	}
	if len(matches) > 1 || (len(matches) == 0 && o.Key == "") {
		return nil
	}
	var old model.Offer
	if len(matches) == 1 {
		old = matches[0]
	}
	o.ID = old.ID
	if old.ID == 0 || (o.EvidenceRank >= old.EvidenceRank && !o.OffersSeenAt.Before(old.OffersSeenAt)) {
		if old.ID != 0 {
			o.Key = old.Key
			o.PlanKey = cmp.Or(o.PlanKey, old.PlanKey)
			o.ProductID = cmp.Or(o.ProductID, old.ProductID)
			o.Terms.PurchaseURL = cmp.Or(o.Terms.PurchaseURL, old.Terms.PurchaseURL)
			if o.Availability == "unknown" {
				o.Availability = old.Availability
			}
			if o.Terms.Price == "" && old.Terms.Price != "" {
				o.Terms = old.Terms
			}
			if reflect.DeepEqual(o.Terms, old.Terms) && o.Availability == old.Availability {
				o.ChangedAt = old.ChangedAt
			}
		}
		if err := tx.Save(&o).Error; err != nil {
			return err
		}
		if o.ChangedAt.After(c.Changed) {
			c.Changed = o.ChangedAt
		}
		if o.VerifiedAt != nil && (c.Checked == nil || !o.OffersSeenAt.Before(*c.Checked)) {
			c.Verified = o.VerifiedAt
			c.Method = "website"
			c.Confirmed = now
			if c.State == model.Hidden {
				c.State = model.Active
			}
		}
		if o.ExpiresAt != nil && (c.Verified == nil || o.VerifiedAt != nil) {
			c.ExpiresAt = o.ExpiresAt
		}
		if o.Availability == "expired" && o.EvidenceRank >= 2 {
			c.State = model.Ended
			c.Reason = "活动已结束"
		}
		if err := refreshStock(tx, &c); err != nil {
			return err
		}
		c.Revision++
		if err := tx.Save(&c).Error; err != nil {
			return err
		}
		if err := recordPrice(tx, o, item.Evidence.Kind, c.Method); err != nil {
			return err
		}
	}
	for _, e := range append(item.Additional, item.Evidence) {
		e.DealID = o.ID
		if err := tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&e).Error; err != nil {
			return err
		}
	}
	return nil
}

/*
refreshStock
@Description 仅在全部明细售罄时隐藏活动；部分售罄仍展示并追踪补货。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param tx *gorm.DB 当前数据库事务
@Param c *model.Campaign 当前活动
@Return err error 失败原因，成功为 nil
*/
func refreshStock(tx *gorm.DB, c *model.Campaign) error {
	if c.Terminal() {
		c.TrackStock = false
		return nil
	}
	var total, sold int64
	q := tx.Model(&model.Offer{}).Where("campaign_id = ?", c.ID)
	if err := q.Count(&total).Error; err != nil {
		return err
	}
	if err := q.Where("availability = 'sold_out'").Count(&sold).Error; err != nil {
		return err
	}
	c.TrackStock = sold > 0
	if sold > 0 && total == sold {
		c.State = model.Stock
	} else if c.State == model.Stock && total > sold {
		c.State = model.Active
	}
	return nil
}

/*
comparison
@Description 定义价格可比范围。无法确定同款配置时只比较当前明细的历史。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param o model.Offer 套餐明细
@Return key string 价格历史分组键
*/
func comparison(o model.Offer) string {
	t := o.Terms
	id := cmp.Or(o.ProductID, t.Plan)
	if t.Configuration == "" && o.ProductID == "" {
		id = fmt.Sprintf("offer:%d", o.ID)
	}
	key, _ := json.Marshal([]any{o.MerchantID, id, t.Configuration, t.Region, t.Currency, t.BillingMonths, t.Eligibility, t.Conditions, t.RenewalCurrency, t.RenewalMonths, t.Coupon})
	return string(key)
}

/*
recordPrice
@Description 仅当可购买报价的比较口径、首付或续费发生变化时追加历史点。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param tx *gorm.DB 当前数据库事务
@Param o model.Offer 套餐明细
@Param source string 价格证据来源
@Param method string 核验方式
@Return err error 失败原因，成功为 nil
*/
func recordPrice(tx *gorm.DB, o model.Offer, source, method string) error {
	if o.Terms.Price == "" || model.IsInactive(o.Availability) {
		return nil
	}
	var last model.PricePoint
	key := comparison(o)
	if err := tx.Where("offer_id = ?", o.ID).Order("id DESC").Limit(1).Find(&last).Error; err != nil {
		return err
	}
	if last.Comparison == key && last.Price == o.Terms.Price && last.Renewal == o.Terms.RenewalPrice {
		return nil
	}
	return tx.Create(&model.PricePoint{Comparison: key, OfferID: o.ID, CampaignID: o.CampaignID, At: o.ChangedAt, Price: o.Terms.Price, Renewal: o.Terms.RenewalPrice, Source: source, Method: method}).Error
}

/*
ListCampaigns
@Description 按明细条件筛选活动，再按活动分页，排除过期和应隐藏的记录。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param ctx context.Context 请求上下文和取消信号
@Param f request.ListDealsRequest 列表筛选与分页条件
@Param now time.Time 本轮处理时间
@Return rows []model.Campaign 符合条件的活动
@Return total int64 匹配条件的活动总数
@Return err error 失败原因，成功为 nil
*/
func (s *Store) ListCampaigns(ctx context.Context, f request.ListDealsRequest, now time.Time) ([]model.Campaign, int64, error) {
	db := s.db.WithContext(ctx)
	q := db.Model(&model.Offer{})
	if f.Keyword != "" {
		p := containsPattern(f.Keyword)
		q = q.Where(`(merchant LIKE ? ESCAPE '\' OR plan LIKE ? ESCAPE '\' OR configuration LIKE ? ESCAPE '\' OR coupon LIKE ? ESCAPE '\' OR campaign_id IN (?))`, p, p, p, p, db.Model(&model.Campaign{}).Select("id").Where(`title LIKE ? ESCAPE '\'`, p))
	}
	if f.Region != "" {
		q = q.Where(`region LIKE ? ESCAPE '\'`, containsPattern(f.Region))
	}
	if f.BillingMonths != nil {
		q = q.Where("billing_months = ?", *f.BillingMonths)
	}
	q = db.Model(&model.Campaign{}).Where("state = ? AND (expires_at IS NULL OR expires_at > ?) AND confirmed > ? AND id IN (?)", model.Active, now.UTC(), now.UTC().Add(-s.HideAfter), q.Select("campaign_id"))
	if f.Source != "" {
		ids := db.Model(&model.SourceEvidence{}).Select("deal_id").Where("kind = ?", f.Source)
		q = q.Where("id IN (?)", db.Model(&model.Offer{}).Select("campaign_id").Where("id IN (?)", ids))
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []model.Campaign
	err := q.Order("changed DESC, id DESC").Offset((f.Page - 1) * f.PageSize).Limit(f.PageSize).Find(&rows).Error
	return rows, total, err
}

/*
containsPattern
@Description 转义 SQLite 通配符后构造字面量子串查询。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param s string 需按字面量匹配的关键词
@Return pattern string 转义后的 LIKE 模式
*/
func containsPattern(s string) string {
	return "%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s) + "%"
}

/*
Options
@Description 按活动 ID 批量查询套餐明细。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param ctx context.Context 请求上下文和取消信号
@Param ids []uint 活动 ID 列表
@Return options []model.Offer 对应活动的明细
@Return err error 失败原因，成功为 nil
*/
func (s *Store) Options(ctx context.Context, ids []uint) ([]model.Offer, error) {
	var rows []model.Offer
	err := s.db.WithContext(ctx).Where("campaign_id IN ?", ids).Order("id").Find(&rows).Error
	return rows, err
}

/*
ListEvidence
@Description 按套餐明细 ID 批量读取来源证据，最近观察的排在前面。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param ctx context.Context 请求上下文和取消信号
@Param ids []uint 套餐明细 ID 列表
@Return evidence []model.SourceEvidence 对应明细的证据
@Return err error 失败原因，成功为 nil
*/
func (s *Store) ListEvidence(ctx context.Context, ids []uint) ([]model.SourceEvidence, error) {
	var rows []model.SourceEvidence
	err := s.db.WithContext(ctx).Where("deal_id IN ?", ids).Order("seen_at DESC").Find(&rows).Error
	return rows, err
}

/*
History
@Description 按比较键汇总同款历史，再按当前明细 ID 返回。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param ctx context.Context 请求上下文和取消信号
@Param options []model.Offer 当前套餐明细
@Return history map[uint][]model.PricePoint 按明细 ID 归组的历史价格
@Return err error 失败原因，成功为 nil
*/
func (s *Store) History(ctx context.Context, options []model.Offer) (map[uint][]model.PricePoint, error) {
	var keys []string
	for _, o := range options {
		if o.Terms.Price != "" {
			keys = append(keys, comparison(o))
		}
	}
	var rows []model.PricePoint
	if err := s.db.WithContext(ctx).Where("comparison IN ?", keys).Order("at DESC").Find(&rows).Error; err != nil {
		return nil, err
	}
	grouped := map[string][]model.PricePoint{}
	for _, p := range rows {
		grouped[p.Comparison] = append(grouped[p.Comparison], p)
	}
	result := map[uint][]model.PricePoint{}
	for _, o := range options {
		result[o.ID] = grouped[comparison(o)]
	}
	return result, nil
}
