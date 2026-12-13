package service

import (
	"context"
	"errors"
	"time"

	"VPSBenchmarkBackend/internal/deals/model"
	"VPSBenchmarkBackend/internal/deals/request"
	"VPSBenchmarkBackend/internal/deals/response"
)

// ErrStoreUnavailable 表示 Deals 依赖尚未就绪，接口层据此区分暂不可用与空列表。
var ErrStoreUnavailable = errors.New("deals store unavailable")

/*
ListDeals
@Description 使用服务当前时钟查询公开活动。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param ctx context.Context 请求上下文和取消信号
@Param f request.ListDealsRequest 列表筛选与分页条件
@Return deals []response.Deal 活动及对应套餐
@Return total int64 匹配条件的活动总数
@Return err error 失败原因，成功为 nil
*/
func ListDeals(ctx context.Context, f request.ListDealsRequest) ([]response.Deal, int64, error) {
	if scheduled == nil {
		return nil, 0, ErrStoreUnavailable
	}
	return scheduled.List(ctx, f, time.Now())
}

/*
List
@Description 在同一配置版本下查询活动分页并生成购买链接。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param ctx context.Context 请求上下文和取消信号
@Param f request.ListDealsRequest 列表筛选与分页条件
@Param now time.Time 本轮处理时间
@Return deals []response.Deal 活动及对应套餐
@Return total int64 匹配条件的活动总数
@Return err error 失败原因，成功为 nil
@Modify description 固定本次查询使用的推广规则版本。
*/
func (p *Pipeline) List(ctx context.Context, f request.ListDealsRequest, now time.Time) ([]response.Deal, int64, error) {
	// 整页使用同一版商家配置，避免热导入期间不同套餐使用不同的推广规则。
	p.configMu.RLock()
	defer p.configMu.RUnlock()
	rows, total, err := p.store.ListCampaigns(ctx, f, now)
	if err != nil {
		return nil, 0, err
	}
	items, err := p.details(ctx, rows)
	return items, total, err
}

/*
details
@Description 批量关联套餐、价格和证据，在输出阶段应用推广规则。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param ctx context.Context 请求上下文和取消信号
@Param rows []model.Campaign 待组装的活动列表
@Return deals []response.Deal 活动及对应套餐
@Return err error 失败原因，成功为 nil
*/
func (p *Pipeline) details(ctx context.Context, rows []model.Campaign) ([]response.Deal, error) {
	result := make([]response.Deal, len(rows))
	if len(rows) == 0 {
		return result, nil
	}
	// 先按分页顺序建立活动索引。公开核验标记取 Verified，不能把首次发现时的 Confirmed 当核验。
	var ids []uint
	index := map[uint]*response.Deal{}
	for i, c := range rows {
		ids = append(ids, c.ID)
		status := "unverified"
		if c.Verified != nil {
			status = "verified"
		}
		result[i] = response.Deal{ID: c.ID, Title: c.Title, Merchant: c.Merchant, ExpiresAt: c.ExpiresAt, UpdatedAt: c.Changed, FirstSeen: c.FirstSeen, VerifiedAt: c.Verified, Method: c.Method, Verification: status}
		index[c.ID] = &result[i]
	}
	// 按整页批量查询所有套餐和价格历史，避免对每个活动分别查询。
	options, err := p.store.Options(ctx, ids)
	if err != nil {
		return nil, err
	}
	history, err := p.store.History(ctx, options)
	if err != nil {
		return nil, err
	}
	// 接下来证据查询用的是套餐 ID，通过反向索引归并到所属活动。
	ids = nil
	byOption := map[uint]*response.Deal{}
	for _, o := range options {
		d := index[o.CampaignID]
		ids = append(ids, o.ID)
		byOption[o.ID] = d
		// AFF 只在响应副本上生成，数据库保留原始地址用于复查和规则变更。
		link, aff := p.merchantByID[o.MerchantID].PurchaseLink(o.Terms.PurchaseURL)
		o.Terms.PurchaseURL = link
		if len(d.Options) == 0 {
			// 首个套餐兼作活动摘要，完整明细始终保留在 Options。
			d.OfferTerms = o.Terms
			d.Affiliate = aff
		}
		d.Options = append(d.Options, response.Option{OfferTerms: o.Terms, ID: o.ID, Availability: o.Availability, Affiliate: aff, History: history[o.ID]})
	}
	evidence, err := p.store.ListEvidence(ctx, ids)
	if err != nil {
		return nil, err
	}
	// 同一活动下多个套餐可能引用同一页面，按活动和证据键去重，优先保留最近记录。
	seen := map[uint]map[string]bool{}
	for _, e := range evidence {
		d := byOption[e.DealID]
		if seen[d.ID] == nil {
			seen[d.ID] = map[string]bool{}
		}
		if seen[d.ID][e.Key] {
			continue
		}
		seen[d.ID][e.Key] = true
		if e.Kind == "email" {
			// 内部邮件定位符和作者只供核验，不出现在公开来源列表。
			e.URL = ""
			e.Author = ""
		}
		d.Sources = append(d.Sources, e)
	}
	return result, nil
}
