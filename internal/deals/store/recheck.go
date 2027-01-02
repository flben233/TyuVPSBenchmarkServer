package store

import (
	"context"
	"time"

	"VPSBenchmarkBackend/internal/deals/model"
	reports "VPSBenchmarkBackend/internal/report/store"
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
	// 公共论坛没有绑定商家；有明确商家时，查询失败也暂缓处理。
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
	// 已有实测或历史报价的商家仍有公开内容，需要保留稳定地址。
	live := tx.Model(&model.Campaign{}).Select("merchant_id").Where("state IN ? OR track_stock OR (state = ? AND id IN (?))",
		[]string{model.Active, model.Hidden, model.Stock}, model.Ended, pricedCampaigns(tx))
	q := tx
	if tx.Migrator().HasTable("benchmark_results") {
		q = q.Where("id NOT IN (?)", tx.Table("benchmark_results").Select("merchant_id").Where("merchant_id IS NOT NULL"))
	}
	// 被停用的商家是持久黑名单。来源尚未首次轮询时默认启用。
	deleted := q.Where(`manual = false AND disabled = false AND id NOT IN (?) AND NOT EXISTS (
		SELECT 1 FROM json_each(deals_vendors.sources) AS binding
		LEFT JOIN deals_source_progress AS progress ON progress.source_id = binding.value
		WHERE COALESCE(progress.disabled, 0) = 0)`, live).Delete(&model.Vendor{})
	if deleted.Error != nil || deleted.RowsAffected == 0 {
		return deleted.Error
	}
	return reports.SyncMerchants(tx, "", "")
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
		// 即使已有复查任务占用也要准时转换状态。修订号递增会使尚未返回的旧结论失效。
		for _, r := range targets {
			changes := map[string]any{"state": r.state, "reason": r.reason, "revision": gorm.Expr("revision + 1")}
			// 暂时隐藏仍要跟踪补货，只有终态清除库存追踪。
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
	// 只有挑选新任务时才排除被占用的活动。查询只是预筛，最终所有权由 Enqueue 的主键约束确定。
	var rows []model.Campaign
	disabled := db.Model(&model.Vendor{}).Select("id").Where("disabled")
	err = db.Where("state IN ? AND next_check <= ? AND merchant_id NOT IN (?)", []string{model.Active, model.Hidden, model.Stock}, now, disabled).
		Where("retry_mode <> ?", model.RetryBlocked).
		Where("id NOT IN (?)", db.Model(&model.TaskClaim{}).Select("key")).
		Order("next_check,id").Limit(24).Find(&rows).Error
	return rows, err
}

// CampaignData 单场活动的资料，证据保持从新到旧的顺序。
type CampaignData struct {
	Vendor   model.Vendor           // 自动商家的登记主机和名称
	Options  []model.Offer          // 本活动套餐
	Evidence []model.SourceEvidence // 关联来源
}

/*
ReviewInputs
@Description 批量读取本轮复查的套餐、证据和停用来源，避免按活动及证据反复查询。
@Create OpenCode 2026-12-14
@Param ctx context.Context 调度上下文
@Param rows []model.Campaign 到期活动
@Return inputs map[uint]*CampaignData 按活动隔离的资料
@Return disabled []string 已停用来源
@Return err error 数据库错误
*/
func (s *Store) ReviewInputs(ctx context.Context, rows []model.Campaign) (map[uint]*CampaignData, []string, error) {
	inputs, _, err := s.CampaignData(ctx, rows)
	if err != nil {
		return nil, nil, err
	}
	merchants := make([]string, len(rows))
	for i, c := range rows {
		merchants[i] = c.MerchantID
	}
	var vendors []model.Vendor
	if err := s.db.WithContext(ctx).Select("id", "host", "name").Where("id IN ? AND NOT disabled", merchants).Find(&vendors).Error; err != nil {
		return nil, nil, err
	}
	byID := map[string]model.Vendor{}
	for _, v := range vendors {
		byID[v.ID] = v
	}
	for _, c := range rows {
		inputs[c.ID].Vendor = byID[c.MerchantID]
	}
	var disabled []string
	err = s.db.WithContext(ctx).Model(&model.SourceProgress{}).Where("disabled").Pluck("source_id", &disabled).Error
	return inputs, disabled, err
}

/*
CampaignData
@Description 列表、详情和复查共用按活动归组的套餐与证据，保留套餐列表供批量比价。
@Create OpenCode 2026-12-14
@Param ctx context.Context 查询上下文
@Param rows []model.Campaign 目标活动
@Return inputs map[uint]*CampaignData 按活动隔离的资料
@Return opts []model.Offer 全部套餐
@Return err error 数据库错误
*/
func (s *Store) CampaignData(ctx context.Context, rows []model.Campaign) (map[uint]*CampaignData, []model.Offer, error) {
	inputs := make(map[uint]*CampaignData, len(rows))
	ids := make([]uint, len(rows))
	for i, c := range rows {
		ids[i], inputs[c.ID] = c.ID, &CampaignData{}
	}
	opts, err := s.Options(ctx, ids)
	if err != nil {
		return nil, nil, err
	}
	// 证据表关联的是套餐 ID，不是活动 ID。
	owner := make(map[uint]*CampaignData, len(opts))
	ids = make([]uint, len(opts))
	for i, o := range opts {
		row := inputs[o.CampaignID]
		row.Options = append(row.Options, o)
		ids[i], owner[o.ID] = o.ID, row
	}
	ev, err := s.ListEvidence(ctx, ids)
	if err != nil {
		return nil, nil, err
	}
	for _, e := range ev {
		row := owner[e.DealID]
		row.Evidence = append(row.Evidence, e)
	}
	return inputs, opts, nil
}

// Review 模型返回的活动复查结论。
type Review struct {
	EvidenceID string               `json:"evidence_id,omitempty"` // 公开页面的快照标识
	Coupons    []CouponVerification `json:"coupons,omitempty"`     // 逐套餐验券结果
	Image      int                  `json:"image"`                 // 支撑结论的图片编号
	Verdict    string               `json:"verdict"`               // 活动有效、售罄、失效或无法确认
	Reason     string               `json:"reason"`                // 状态变更或核验原因
	URL        string               `json:"url"`                   // 公开来源链接
	Quote      string               `json:"quote"`                 // 支撑结论的原文摘录
	Method     string               `json:"-"`                     // 核验方式
	Options    []OptionReview       `json:"options"`               // 活动下的套餐明细
	CheckURLs  []string             `json:"check_urls,omitempty"`  // 复查指纹监控链接
}

// CouponVerification 记录模型判定的券码状态及整期金额。
type CouponVerification struct {
	OptionID      uint   `json:"option_id"`      // 目标套餐
	Status        string `json:"status"`         // 模型判断的验券结果
	Coupon        string `json:"coupon"`         // 公开券码
	Currency      string `json:"currency"`       // 结算币种
	BillingMonths int    `json:"billing_months"` // 结算周期
	PriceBefore   string `json:"price_before"`   // 试券前整期实付
	PriceAfter    string `json:"price_after"`    // 试券后整期实付

}

// OptionReview 本轮可更新的单项库存、价格及推广链接。
type OptionReview struct {
	ID               uint   `json:"id"`                      // 记录标识
	Availability     string `json:"availability"`            // 当前库存或失效状态
	Price            string `json:"price"`                   // 首期实付金额
	AffiliateURL     string `json:"affiliate_url,omitempty"` // 复查时按最新商家规则生成的推广地址
	AffiliateVersion string `json:"-"`                       // 生成时的商家推广规则摘要
	Quote            string `json:"quote"`                   // 支撑结论的原文摘录
}

/*
Reviewed
@Description 仅在活动版本未变化时提交复查结果，避免覆盖并发人工下架或纠错。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param ctx context.Context 请求上下文和取消信号
@Param c model.Campaign 当前活动
@Param r Review 模型返回的复查结论
@Param now time.Time 本轮处理时间
@Return err error 失败原因，成功为 nil
*/
func (s *Store) Reviewed(ctx context.Context, c model.Campaign, r Review, now time.Time) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// 条件更新锁定当前修订版。版本已变时不再写套餐、价格历史或下次检查时间。
		claim := tx.Model(&model.Campaign{}).Where("id = ? AND revision = ?", c.ID, c.Revision).Update("revision", c.Revision+1)
		if claim.RowsAffected == 0 || claim.Error != nil {
			return claim.Error
		}
		// Checked 记录本次检查，Confirmed 只在活动仍有效或仅售罄时续期。
		c.Revision++
		c.Checked = &now
		c.LastAIReview = &now
		c.ReviewFailures = 0
		c.RetryMode = ""
		c.NextCheck = now.Add(s.Recheck)
		c.Reason = r.Reason
		// 模型返回有效监控链接时覆盖并清空旧指纹，待事务外按新链接重算基准指纹。
		if len(r.CheckURLs) > 0 {
			c.CheckURLs = r.CheckURLs
			c.ReviewHash = ""
		}
		switch r.Verdict {
		case "invalid":
			c.State = model.Ended
			c.TrackStock = false
		case "valid", "sold_out", "inventory":
			// 部分套餐缺货只能更新库存，不能延长整场活动的确认期限。
			if r.Verdict != "inventory" {
				c.Confirmed = now
				if r.Method == "cart" || r.Method == "website" {
					c.Verified = &now
					c.Method = r.Method
				}
				if c.State == model.Hidden {
					c.State = model.Active
				}
			}
			if r.Verdict == "sold_out" {
				if err := tx.Model(&model.Offer{}).Where("campaign_id = ?", c.ID).Update("availability", "sold_out").Error; err != nil {
					return err
				}
			}
			// 只更新通过 service 层核验的明细，查询时再限制活动归属。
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
				// 复查只更新已有可比价格；无明确原价的通用折扣不能据此变成定价套餐。
				if change.Price != "" && o.Terms.Price != "" && change.Price != o.Terms.Price {
					o.Terms.Price = change.Price
					o.ChangedAt = now
					c.Changed = now
					if err := recordPrice(tx, o, r.Method, r.Method); err != nil {
						return err
					}
				}
				// 商家更新 AFF 后，复查可顺带刷新有效套餐的推广链接，不视为活动价格或库存变动。
				if change.AffiliateURL != "" && change.AffiliateVersion != "" {
					o.AffiliateURL = change.AffiliateURL
					o.AffiliateVersion = change.AffiliateVersion
				}
				o.OffersSeenAt = now
				if err := tx.Save(&o).Error; err != nil {
					return err
				}
			}
			// 先写完各套餐再汇总，不能用最后处理的单个套餐代表整场活动。
			if err := refreshStock(tx, &c); err != nil {
				return err
			}
		}
		if err := tx.Save(&c).Error; err != nil {
			return err
		}
		// 活动终结可能使自动登记商家失去最后一条追踪记录。
		if c.Terminal() {
			return cleanup(tx)
		}
		return nil
	})
}

/*
FingerprintRenewed
@Description 当 CheckURLs 内容指纹与基准一致时，无需调用模型，直接续期确认时间与下次复查时间。
@Create Antigravity 2027-01-02
@Param ctx context.Context 请求上下文
@Param c model.Campaign 当前活动
@Param now time.Time 本轮复查时间
@Return err error 数据库错误
*/
func (s *Store) FingerprintRenewed(ctx context.Context, c model.Campaign, now time.Time) error {
	return s.db.WithContext(ctx).Model(&model.Campaign{}).
		Where("id = ? AND revision = ?", c.ID, c.Revision).
		Updates(map[string]any{
			"checked":         &now,
			"confirmed":       now,
			"next_check":      now.Add(s.Recheck),
			"review_failures": 0,
			"retry_mode":      "",
		}).Error
}

/*
CampaignsForHash
@Description 按活动 ID 或业务键批量读取需要计算基准指纹的活跃活动。
@Create Antigravity 2027-01-02
@Param ctx context.Context 查询上下文
@Param ids []uint 活动 ID 列表
@Param keys []string 活动业务键列表
@Return rows []model.Campaign 匹配的活动列表
@Return err error 数据库错误
*/
func (s *Store) CampaignsForHash(ctx context.Context, ids []uint, keys []string) ([]model.Campaign, error) {
	q := s.db.WithContext(ctx).Where("state IN ?", []string{model.Active, model.Stock})
	switch {
	case len(ids) > 0 && len(keys) > 0:
		q = q.Where("id IN ? OR key IN ?", ids, keys)
	case len(ids) > 0:
		q = q.Where("id IN ?", ids)
	case len(keys) > 0:
		q = q.Where("key IN ?", keys)
	default:
		return nil, nil
	}
	var rows []model.Campaign
	err := q.Find(&rows).Error
	return rows, err
}

/*
SetReviewHash
@Description 在事务外按修订号乐观锁写入基准指纹，不递增修订号。
@Create Antigravity 2027-01-02
@Param ctx context.Context 写入上下文
@Param id uint 活动 ID
@Param revision uint 写入前的修订号
@Param hash string 监控链接内容的 SHA-256 指纹
@Return err error 数据库错误
*/
func (s *Store) SetReviewHash(ctx context.Context, id, revision uint, hash string) error {
	return s.db.WithContext(ctx).Model(&model.Campaign{}).
		Where("id = ? AND revision = ?", id, revision).
		Update("review_hash", hash).Error
}
