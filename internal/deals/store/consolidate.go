package store

import (
	"errors"
	"fmt"
	"strings"

	"VPSBenchmarkBackend/internal/deals/model"
	"VPSBenchmarkBackend/internal/deals/request"
	"gorm.io/gorm"
)

/*
consolidate
@Description 在管理事务中校验并归并一场活动的重复明细，保留证据、比价记录及原活动键。
@Create OpenCode 2026-12-15
@Param tx *gorm.DB 管理事务
@Param r request.Manage 目标活动、套餐映射和参与活动的修订号
@Return err error 无效方案、过时版本或数据库错误
*/
func consolidate(tx *gorm.DB, r request.Manage) error {
	invalid := errors.New("invalid or stale consolidation")
	if r.ID == 0 || len(r.Duplicates) == 0 {
		return invalid
	}
	ids := make([]uint, 0, len(r.Duplicates)*2)
	for from, to := range r.Duplicates {
		if _, chain := r.Duplicates[to]; chain || from == 0 || to == 0 {
			return invalid
		}
		ids = append(ids, from, to)
	}
	var offers []model.Offer
	if err := tx.Where("id IN ?", ids).Find(&offers).Error; err != nil {
		return err
	}
	byID := map[uint]model.Offer{}
	campaigns := map[uint]*model.Campaign{}
	for _, o := range offers {
		byID[o.ID] = o
		if campaigns[o.CampaignID] != nil {
			continue
		}
		var c model.Campaign
		if err := tx.First(&c, o.CampaignID).Error; err != nil {
			return err
		}
		version, ok := r.Revisions[c.ID]
		if !ok || version != c.Revision || c.Terminal() || c.MerchantID != o.MerchantID {
			return invalid
		}
		campaigns[c.ID] = &c
	}
	// 不推断不同账期、机房或人群是否等价，冲突留待人工核实。
	target := campaigns[r.ID]
	if target == nil {
		return invalid
	}
	for from, to := range r.Duplicates {
		src, dst := byID[from], byID[to]
		if src.ID == 0 || dst.CampaignID != r.ID || src.MerchantID != target.MerchantID || dst.MerchantID != target.MerchantID {
			return invalid
		}
		c := campaigns[src.CampaignID]
		a, b := src.Terms, dst.Terms
		if !strings.EqualFold(c.Edition, target.Edition) || !strings.EqualFold(a.Coupon, b.Coupon) ||
			!strings.EqualFold(a.Region, b.Region) || a.Currency != b.Currency || a.Eligibility != b.Eligibility ||
			(a.BillingMonths == nil) != (b.BillingMonths == nil) || a.BillingMonths != nil && *a.BillingMonths != *b.BillingMonths {
			return invalid
		}
	}
	if !r.Apply {
		return nil
	}
	for from, to := range r.Duplicates {
		// 同页的不同快照加上原明细编号，不能覆盖目标已有的引文。
		if err := tx.Model(&model.SourceEvidence{}).Where("deal_id = ?", from).Updates(map[string]any{
			"deal_id": to, "key": gorm.Expr("key || ?", fmt.Sprintf(":merged:%d", from)),
		}).Error; err != nil {
			return err
		}
		// 仅迁移归属，不能把原本不同配置的历史价强行改成可比价。
		if err := tx.Model(&model.PricePoint{}).Where("offer_id = ?", from).Updates(map[string]any{"offer_id": to, "campaign_id": r.ID}).Error; err != nil {
			return err
		}
		if err := tx.Delete(&model.Offer{}, from).Error; err != nil {
			return err
		}
	}
	for _, c := range campaigns {
		// 空活动保留原键阻止重发；仍有其他套餐时按剩余库存继续跟踪。
		var count int64
		if err := tx.Model(&model.Offer{}).Where("campaign_id = ?", c.ID).Count(&count).Error; err != nil {
			return err
		}
		if count == 0 {
			c.MergedInto = r.ID
			c.State, c.TrackStock, c.Reason = model.Stopped, false, fmt.Sprintf("已归并至活动 %d", r.ID)
			if c.FirstSeen.Before(target.FirstSeen) {
				target.FirstSeen = c.FirstSeen
			}
		} else if err := refreshStock(tx, c); err != nil {
			return err
		}
		c.Revision++
		if c.ID != r.ID {
			if err := tx.Save(c).Error; err != nil {
				return err
			}
		}
	}
	return tx.Save(target).Error
}
