package service

import (
	"context"
	"time"

	"VPSBenchmarkBackend/internal/deals/model"
	"VPSBenchmarkBackend/internal/deals/response"
)

func (p *Pipeline) publicDetails(ctx context.Context, rows []model.Campaign, now time.Time) ([]response.Deal, error) {
	items, err := p.details(ctx, rows)
	if err != nil || len(rows) == 0 {
		return items, err
	}
	merchants, err := p.store.Merchants(ctx, rows)
	if err != nil {
		return nil, err
	}
	for i := range items {
		d := &items[i]
		if v := merchants[d.MerchantID]; v != nil {
			d.MerchantHost, d.ReportCount = v.Host, v.ReportCount
		}
		for j := range d.Sources {
			e := &d.Sources[j]
			if e.Kind == "email" {
				e.Quote, e.View = "", ""
			}
		}
		if d.ExpiresAt != nil && !d.ExpiresAt.After(now) {
			d.State = model.Ended
		}
		// 归档活动仅展示历史条款，售罄或已失效的报价不提供购买入口。
		for j := range d.Options {
			o := &d.Options[j]
			if d.State != model.Active || model.IsInactive(o.Availability) {
				o.PurchaseURL, o.Affiliate = "", false
			}
		}
		if len(d.Options) > 0 {
			d.PurchaseURL, d.Affiliate = d.Options[0].PurchaseURL, d.Options[0].Affiliate
		}
	}
	return items, nil
}

func DealPage(ctx context.Context, id uint) (response.Deal, error) {
	p := scheduled
	if p == nil {
		return response.Deal{}, ErrStoreUnavailable
	}
	p.configMu.RLock()
	defer p.configMu.RUnlock()
	now := time.Now()
	row, err := p.store.PageCampaign(ctx, id, now)
	if err != nil {
		return response.Deal{}, err
	}
	items, err := p.publicDetails(ctx, []model.Campaign{row}, now)
	if err != nil {
		return response.Deal{}, err
	}
	item := items[0]
	if item.ReportCount > 0 {
		item.Reports, err = p.store.RecentReports(ctx, item.MerchantID)
	}
	return item, err
}

func MerchantPage(ctx context.Context, host string, page int) (response.MerchantPage, error) {
	p := scheduled
	if p == nil {
		return response.MerchantPage{}, ErrStoreUnavailable
	}
	p.configMu.RLock()
	defer p.configMu.RUnlock()
	now := time.Now()
	result, rows, err := p.store.MerchantPage(ctx, host, page, now)
	if err == nil {
		result.Deals, err = p.publicDetails(ctx, rows, now)
	}
	return result, err
}

func PageLinks(ctx context.Context) ([]response.PageLink, error) {
	if scheduled == nil {
		return nil, ErrStoreUnavailable
	}
	return scheduled.store.PageLinks(ctx, time.Now())
}
