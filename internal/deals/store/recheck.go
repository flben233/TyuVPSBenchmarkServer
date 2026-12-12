package store

import (
	"context"
	"time"

	"VPSBenchmarkBackend/internal/deals/model"
	"gorm.io/gorm"
)

/*
Disabled
@Description 检查商家是否暂停，查询失败时暂停处理以尊重人工管理状态。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param ctx context.Context 请求上下文和取消信号
@Param id string 待查询的标识
@Return disabled bool 是否应跳过该商家
*/
func (s *Store) Disabled(ctx context.Context, id string) bool {
	if id == "" {
		return false
	}
	var n int64
	return s.db.WithContext(ctx).Model(&model.Vendor{}).Where("id = ? AND disabled", id).Count(&n).Error != nil || n != 0
}

/*
cleanup
@Description 只清理不再追踪的 AI 商家；暂时隐藏和等待补货仍算在追踪中。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param tx *gorm.DB 当前数据库事务
@Return err error 失败原因，成功为 nil
*/
func cleanup(tx *gorm.DB) error {
	live := tx.Model(&model.Campaign{}).Select("merchant_id").Where("state IN ? OR track_stock", []string{model.Active, model.Hidden, model.Stock})
	return tx.Where("manual = false AND id NOT IN (?)", live).Delete(&model.Vendor{}).Error
}

/*
Due
@Description 先执行确定性的到期、停追和隐藏规则，再取需要模型复查的活动。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param ctx context.Context 请求上下文和取消信号
@Param now time.Time 本轮处理时间
@Return rows []model.Campaign 符合条件的活动
@Return err error 失败原因，成功为 nil
@Modify description 跳过已由正式 Agent 占用的活动。
*/
func (s *Store) Due(ctx context.Context, now time.Time) ([]model.Campaign, error) {
	db := s.db.WithContext(ctx)
	err := db.Transaction(func(tx *gorm.DB) error {
		// 按优先级执行，已到期或停追的活动不再进入隐藏分支。
		targets := []struct {
			where         string    // 状态切换的条件
			at            time.Time // 比较时间
			state, reason string    // 目标状态和后台展示原因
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
	err = db.Where("state IN ? AND next_check <= ? AND merchant_id NOT IN (?)", []string{model.Active, model.Hidden, model.Stock}, now, disabled).
		Where("id NOT IN (?)", db.Model(&model.TaskClaim{}).Select("key").Where("shadow = false")).
		Order("next_check,id").Limit(24).Find(&rows).Error
	return rows, err
}

// Review 经过证据校验的活动复查结论。
type Review struct {
	Image   int            `json:"image"`   // 支撑结论的图片编号
	Verdict string         `json:"verdict"` // 活动有效、售罄、失效或无法确认
	Reason  string         `json:"reason"`  // 状态变更或核验原因
	URL     string         `json:"url"`     // 公开来源链接
	Quote   string         `json:"quote"`   // 支撑结论的原文摘录
	Method  string         `json:"-"`       // 核验方式
	Options []OptionReview `json:"options"` // 活动下的套餐明细
}

// OptionReview 本轮可更新的单项库存及价格。
type OptionReview struct {
	ID           uint   `json:"id"`           // 记录标识
	Availability string `json:"availability"` // 当前库存或失效状态
	Price        string `json:"price"`        // 首期实付金额
	Quote        string `json:"quote"`        // 支撑结论的原文摘录
}

/*
Reviewed
@Description 仅在活动版本未变化时提交复查结果，避免覆盖并发人工下架或纠错。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param ctx context.Context 请求上下文和取消信号
@Param c model.Campaign 当前活动
@Param r Review 经过证据校验的复查结论
@Param now time.Time 本轮处理时间
@Return err error 失败原因，成功为 nil
*/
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
