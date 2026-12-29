package store

import (
	"context"
	"fmt"
	"net/url"
	"time"

	"VPSBenchmarkBackend/internal/deals/model"
	"VPSBenchmarkBackend/internal/deals/response"
	reports "VPSBenchmarkBackend/internal/report/model"
	reportstore "VPSBenchmarkBackend/internal/report/store"
	"gorm.io/gorm"
)

func pricedCampaigns(db *gorm.DB) *gorm.DB {
	return db.Model(&model.Offer{}).Select("campaign_id").Where("price <> ''")
}

// 详情、商家和站点地图共用可见性。历史页仅保留有实际报价的已结束活动。
func (s *Store) publicPages(db *gorm.DB, now time.Time) *gorm.DB {
	now = now.UTC()
	return db.Model(&model.Campaign{}).
		Where("id IN (?)", db.Model(&model.Offer{}).Select("campaign_id")).
		Where(`((state = ? AND confirmed > ? OR state = ? AND confirmed >= ?) AND (expires_at IS NULL OR expires_at > ?))
			OR ((state = ? OR (state IN ? AND expires_at <= ?)) AND id IN (?))`,
			model.Active, now.Add(-s.HideAfter), model.Stock, now.Add(-model.TrackingLimit), now,
			model.Ended, []string{model.Active, model.Stock}, now, pricedCampaigns(db))
}

func (s *Store) PageCampaign(ctx context.Context, id uint, now time.Time) (model.Campaign, error) {
	db := s.db.WithContext(ctx)
	var row model.Campaign
	// 归并可以跨多次管理操作，直接解析到最终仍公开的目标。
	seen := map[uint]bool{}
	for id != 0 && !seen[id] {
		seen[id] = true
		if err := s.publicPages(db, now).Where("id = ?", id).Limit(1).Find(&row).Error; err != nil || row.ID != 0 {
			return row, err
		}
		var merged model.Campaign
		if err := db.Select("merged_into", "reason").Where("id = ? AND state = ?", id, model.Stopped).
			Where("NOT EXISTS (?)", db.Model(&model.Offer{}).Select("1").Where("campaign_id = ?", id)).
			Limit(1).Find(&merged).Error; err != nil {
			return row, err
		}
		id = merged.MergedInto
		if id == 0 {
			// 旧版归并仅记录了固定格式的原因。
			const format = "已归并至活动 %d"
			if _, err := fmt.Sscanf(merged.Reason, format, &id); err != nil || fmt.Sprintf(format, id) != merged.Reason {
				break
			}
		}
	}
	return row, gorm.ErrRecordNotFound
}

func (s *Store) Merchants(ctx context.Context, rows []model.Campaign) (map[string]*reports.Merchant, error) {
	ids := make([]string, len(rows))
	for i := range rows {
		ids[i] = rows[i].MerchantID
	}
	return reportstore.Merchants(s.db.WithContext(ctx), ids)
}

func (s *Store) RecentReports(ctx context.Context, merchantID string) ([]reports.ReportLink, error) {
	return reportstore.ReportLinks(s.db.WithContext(ctx).Limit(3), merchantID)
}

func (s *Store) MerchantPage(ctx context.Context, host string, page int, now time.Time) (response.MerchantPage, []model.Campaign, error) {
	var result response.MerchantPage
	db := s.db.WithContext(ctx)
	var vendor model.Vendor
	if err := db.Select("id, name, host").Where("host = ?", host).Limit(1).Find(&vendor).Error; err != nil {
		return result, nil, err
	}
	if vendor.ID == "" {
		// 合并后的原官网作为已确认附加域名，仅在唯一匹配时跳转。
		aliases := db.Select("id, name, host").Where("EXISTS (SELECT 1 FROM json_each(deals_vendors.hosts) WHERE value = ?)", host)
		var matches []model.Vendor
		if err := aliases.Limit(2).Find(&matches).Error; err != nil {
			return result, nil, err
		}
		if len(matches) != 1 {
			return result, nil, gorm.ErrRecordNotFound
		}
		vendor = matches[0]
	}
	links, err := reportstore.ReportLinks(db, vendor.ID)
	if err != nil {
		return result, nil, err
	}
	result.Reports = links
	result.Merchant = &reports.Merchant{ID: vendor.ID, Host: vendor.Host, Name: vendor.Name, ReportCount: len(links)}
	q := s.publicPages(db, now).Where("merchant_id = ?", vendor.ID).
		Order("CASE state WHEN 'active' THEN 0 WHEN 'stock' THEN 1 ELSE 2 END, first_seen DESC, id DESC")
	rows, total, err := campaignPage(q, page, 10)
	result.Total = total
	if err == nil && len(rows) == 0 && (page != 1 || len(links) == 0) {
		err = gorm.ErrRecordNotFound
	}
	return result, rows, err
}

func (s *Store) PageLinks(ctx context.Context, now time.Time) ([]response.PageLink, error) {
	db := s.db.WithContext(ctx)
	var rows []model.Campaign
	if err := s.publicPages(db, now).Select("id, merchant_id, changed, verified, expires_at").Order("id").Find(&rows).Error; err != nil {
		return nil, err
	}
	links, err := reportstore.ReportLinks(db, "")
	if err != nil {
		return nil, err
	}
	pages := make([]response.PageLink, 0, len(rows)+len(links))
	updated := map[string]time.Time{}
	add := func(loc, merchant string, at time.Time) {
		entry := response.PageLink{Loc: loc}
		if !at.IsZero() && !at.After(now) {
			entry.LastMod = &at
		}
		pages = append(pages, entry)
		if merchant != "" && !at.Before(updated[merchant]) {
			updated[merchant] = at
		}
	}
	for _, r := range links {
		add("/report/"+url.PathEscape(r.ReportID), r.MerchantID, r.UpdatedAt)
	}
	for _, c := range rows {
		at := c.Changed
		for _, t := range []*time.Time{c.Verified, c.ExpiresAt} {
			if t != nil && t.After(at) && !t.After(now) {
				at = *t
			}
		}
		add(fmt.Sprintf("/deal/%d", c.ID), c.MerchantID, at)
	}
	var vendors []model.Vendor
	if err := db.Select("id, host").Order("host").Find(&vendors).Error; err != nil {
		return nil, err
	}
	for _, v := range vendors {
		if at, ok := updated[v.ID]; ok {
			add("/merchant/"+url.PathEscape(v.Host), "", at)
		}
	}
	return pages, nil
}
