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

type Store struct {
	db                 *gorm.DB
	Recheck, HideAfter time.Duration
}

func Open(db *gorm.DB) (*Store, error) {
	if err := db.AutoMigrate(&model.Candidate{}, &model.SourceProgress{}, &model.Schedule{}, &model.Offer{}, &model.SourceEvidence{}, &model.Campaign{}, &model.PricePoint{}, &model.Vendor{}, &model.Audit{}); err != nil {
		return nil, err
	}
	return &Store{db: db, Recheck: 6 * time.Hour, HideAfter: 7 * 24 * time.Hour}, db.Transaction(migrateOffers)
}

// Old rows lack campaign evidence. Never merge two events merely by SKU.
func migrateOffers(tx *gorm.DB) error {
	var old []model.Offer
	if err := tx.Where("campaign_id IS NULL OR campaign_id = 0").Order("id").Find(&old).Error; err != nil {
		return err
	}
	for _, o := range old {
		c := model.Campaign{ID: o.ID, Key: "legacy:" + o.Key, Merchant: o.Merchant, MerchantID: o.MerchantID, Title: o.Terms.Plan, State: model.Active, FirstSeen: o.ChangedAt, Changed: o.ChangedAt, Confirmed: o.ChangedAt, Verified: o.VerifiedAt, ExpiresAt: o.ExpiresAt}
		if o.VerifiedAt != nil {
			c.Method = "website"
			c.Confirmed = *o.VerifiedAt
		}
		if o.Availability == "expired" {
			c.State = model.Ended
		}
		if o.Availability == "sold_out" {
			c.State = model.Stock
			c.TrackStock = true
		}
		if err := tx.Create(&c).Error; err != nil {
			return err
		}
		o.CampaignID = c.ID
		if err := tx.Model(&o).Update("campaign_id", c.ID).Error; err != nil {
			return err
		}
		if err := recordPrice(tx, o, "legacy", c.Method); err != nil {
			return err
		}
	}
	return nil
}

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

func comparison(o model.Offer) string {
	t := o.Terms
	id := cmp.Or(o.ProductID, t.Plan)
	if t.Configuration == "" && o.ProductID == "" {
		id = fmt.Sprintf("offer:%d", o.ID)
	}
	key, _ := json.Marshal([]any{o.MerchantID, id, t.Configuration, t.Region, t.Currency, t.BillingMonths, t.Eligibility, t.Conditions, t.RenewalCurrency, t.RenewalMonths, t.Coupon})
	return string(key)
}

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
func containsPattern(s string) string {
	return "%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s) + "%"
}

func (s *Store) Options(ctx context.Context, ids []uint) ([]model.Offer, error) {
	var rows []model.Offer
	err := s.db.WithContext(ctx).Where("campaign_id IN ?", ids).Order("id").Find(&rows).Error
	return rows, err
}
func (s *Store) ListEvidence(ctx context.Context, ids []uint) ([]model.SourceEvidence, error) {
	var rows []model.SourceEvidence
	err := s.db.WithContext(ctx).Where("deal_id IN ?", ids).Order("seen_at DESC").Find(&rows).Error
	return rows, err
}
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
