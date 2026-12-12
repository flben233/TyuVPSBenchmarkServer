package store

import (
	"context"
	"time"

	"VPSBenchmarkBackend/internal/deals/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func (s *Store) Register(v model.Vendor) error {
	return s.db.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "id"}}, DoUpdates: clause.AssignmentColumns([]string{"host", "name", "manual"})}).Create(&v).Error
}

func (s *Store) Disabled(ctx context.Context, id string) bool {
	if id == "" {
		return false
	}
	var n int64
	return s.db.WithContext(ctx).Model(&model.Vendor{}).Where("id = ? AND disabled", id).Count(&n).Error != nil || n != 0
}

func cleanup(tx *gorm.DB) error {
	live := tx.Model(&model.Campaign{}).Select("merchant_id").Where("state IN ? OR track_stock", []string{model.Active, model.Hidden, model.Stock})
	return tx.Where("manual = false AND id NOT IN (?)", live).Delete(&model.Vendor{}).Error
}

func (s *Store) Due(ctx context.Context, now time.Time) ([]model.Campaign, error) {
	db := s.db.WithContext(ctx)
	err := db.Transaction(func(tx *gorm.DB) error {
		targets := []struct {
			where         string
			at            time.Time
			state, reason string
		}{
			{"expires_at <= ?", now, model.Ended, "活动到期"},
			{"confirmed < ?", now.Add(-model.TrackingLimit), model.Stopped, "超过 30 天无法核验"},
			{"confirmed <= ? AND state = 'active'", now.Add(-s.HideAfter), model.Hidden, "暂时无法核验"},
		}
		for _, r := range targets {
			changes := map[string]any{"state": r.state, "reason": r.reason, "revision": gorm.Expr("revision + 1")}
			if r.state != model.Hidden {
				changes["track_stock"] = false
			}
			if err := tx.Model(&model.Campaign{}).Where("state IN ?", []string{model.Active, model.Hidden, model.Stock}).Where(r.where, r.at).Updates(changes).Error; err != nil {
				return err
			}
		}
		return cleanup(tx)
	})
	if err != nil {
		return nil, err
	}
	var rows []model.Campaign
	disabled := db.Model(&model.Vendor{}).Select("id").Where("disabled")
	err = db.Where("state IN ? AND next_check <= ? AND merchant_id NOT IN (?)", []string{model.Active, model.Hidden, model.Stock}, now, disabled).Order("next_check,id").Limit(24).Find(&rows).Error
	return rows, err
}

type Review struct {
	Image   int            `json:"image"`
	Verdict string         `json:"verdict"`
	Reason  string         `json:"reason"`
	URL     string         `json:"url"`
	Quote   string         `json:"quote"`
	Method  string         `json:"-"`
	Options []OptionReview `json:"options"`
}
type OptionReview struct {
	ID           uint   `json:"id"`
	Availability string `json:"availability"`
	Price        string `json:"price"`
	Quote        string `json:"quote"`
}

// Commit only if the activity was not changed while waiting for the model.
func (s *Store) Reviewed(ctx context.Context, c model.Campaign, r Review, now time.Time) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		claim := tx.Model(&model.Campaign{}).Where("id = ? AND revision = ?", c.ID, c.Revision).Update("revision", c.Revision+1)
		if claim.RowsAffected == 0 || claim.Error != nil {
			return claim.Error
		}
		c.Revision++
		c.Checked = &now
		c.NextCheck = now.Add(s.Recheck)
		c.Reason = r.Reason
		switch r.Verdict {
		case "invalid":
			c.State = model.Ended
			c.TrackStock = false
		case "valid", "sold_out":
			c.Confirmed = now
			if r.Method == "cart" || r.Method == "website" {
				c.Verified = &now
				c.Method = r.Method
			}
			if c.State == model.Hidden {
				c.State = model.Active
			}
			if r.Verdict == "sold_out" {
				if err := tx.Model(&model.Offer{}).Where("campaign_id = ?", c.ID).Update("availability", "sold_out").Error; err != nil {
					return err
				}
			}
			for _, change := range r.Options {
				var o model.Offer
				if err := tx.Where("campaign_id = ? AND id = ?", c.ID, change.ID).Take(&o).Error; err != nil {
					return err
				}
				if change.Availability == "available" || change.Availability == "sold_out" {
					if o.Availability != change.Availability {
						c.Changed = now
					}
					o.Availability = change.Availability
				}
				if change.Price != "" && o.Terms.Price != "" && change.Price != o.Terms.Price {
					o.Terms.Price = change.Price
					o.ChangedAt = now
					c.Changed = now
					if err := recordPrice(tx, o, r.Method, r.Method); err != nil {
						return err
					}
				}
				o.OffersSeenAt = now
				if err := tx.Save(&o).Error; err != nil {
					return err
				}
			}
			if err := refreshStock(tx, &c); err != nil {
				return err
			}
		}
		if err := tx.Save(&c).Error; err != nil {
			return err
		}
		if c.Terminal() {
			return cleanup(tx)
		}
		return nil
	})
}
