package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"VPSBenchmarkBackend/internal/deals/model"
	"VPSBenchmarkBackend/internal/deals/request"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Overview 组装管理页面之前的持久化数据。
type Overview struct {
	Campaigns []model.Campaign       // 活动记录
	Merchants []model.Vendor         // 商家列表
	Sources   []model.SourceProgress // 关联来源列表
	Pending   map[string]int64       // 待处理候选数量
	Audit     []model.Audit          // 近期管理操作
}

/*
Vendors
@Description 按展示名读取人工及 AI 登记的商家。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param ctx context.Context 请求上下文和取消信号
@Return vendors []model.Vendor 商家注册表快照
@Return err error 失败原因，成功为 nil
*/
func (s *Store) Vendors(ctx context.Context) ([]model.Vendor, error) {
	var rows []model.Vendor
	err := s.db.WithContext(ctx).Order("name").Find(&rows).Error
	return rows, err
}

/*
Vendor
@Description 按主键读取单个自动登记的商家，避免复查每组活动时扫描商家全表。
@Create OpenCode 2026-12-13
@Param ctx context.Context 请求上下文
@Param id string 商家 ID
@Return v model.Vendor 不存在时为零值
@Return err error 查询错误
*/
func (s *Store) Vendor(ctx context.Context, id string) (v model.Vendor, err error) {
	err = s.db.WithContext(ctx).Where("id = ?", id).Limit(1).Find(&v).Error
	return
}

/*
Overview
@Description 读取活动、商家、来源进度、待处理数量和最近操作。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param ctx context.Context 请求上下文和取消信号
@Return overview Overview 后台查询结果
@Return err error 失败原因，成功为 nil
*/
func (s *Store) Overview(ctx context.Context) (Overview, error) {
	// 管理页需要查看隐藏、售罄和终态活动，不能复用公开列表的可见性筛选。
	db := s.db.WithContext(ctx)
	var data Overview
	if err := db.Order("changed desc").Find(&data.Campaigns).Error; err != nil {
		return data, err
	}
	var err error
	if data.Merchants, err = s.Vendors(ctx); err != nil {
		return data, err
	}
	if err := db.Find(&data.Sources).Error; err != nil {
		return data, err
	}
	// 待处理数包含已入队和退避中的候选，因此可能大于 ListPendingCandidates 当前可选数量。
	var counts []struct {
		SourceID string // 来源标识
		N        int64  // 待处理数量
	}
	if err := db.Model(&model.Candidate{}).Select("source_id,count(*) as n").Where("processed_hash <> hash").Group("source_id").Scan(&counts).Error; err != nil {
		return data, err
	}
	data.Pending = map[string]int64{}
	for _, r := range counts {
		data.Pending[r.SourceID] = r.N
	}
	err = db.Order("id desc").Limit(30).Find(&data.Audit).Error
	return data, err
}

/*
Manage
@Description 在一个事务中执行人工操作、更新追踪版本并记入审计日志。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param ctx context.Context 请求上下文和取消信号
@Param actor int64 已认证的操作人 ID
@Param r request.Manage 管理动作及目标参数
@Return err error 失败原因，成功为 nil
@Modify description 支持将 Agent 思考强度设为 max。
*/
func (s *Store) Manage(ctx context.Context, actor int64, r request.Manage) error {
	now := time.Now().UTC()
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		target := r.Key
		var result *gorm.DB
		switch r.Action {
		case "reasoning":
			// 与清单共用单行配置，但只更新推理字段，不能覆盖同时保存的来源 JSON。
			effort := r.Key
			switch effort {
			case "default":
				effort = ""
			case "none", "minimal", "low", "medium", "high", "xhigh", "max":
			default:
				return errors.New("invalid reasoning effort")
			}
			upsert := clause.OnConflict{Columns: []clause.Column{{Name: "id"}}, DoUpdates: clause.AssignmentColumns([]string{"reasoning_effort", "updated_at"})}
			result = tx.Clauses(upsert).Create(&model.SourceRegistry{ID: 1, ReasoningEffort: effort})
		case "source", "collect":
			// 尚未轮询过的来源也可停用。清空 NextPoll 表示下轮调度到期，不重置增量游标。
			state := model.SourceProgress{SourceID: r.Key}
			if err := tx.Where("source_id = ?", r.Key).FirstOrCreate(&state).Error; err != nil {
				return err
			}
			if r.Action == "collect" && state.Disabled {
				return errors.New("source disabled")
			}
			result = tx.Model(&state).Updates(map[string]any{"next_poll": time.Time{}, "disabled": r.Disabled})
		case "register":
			// 独立人工注册只建立商家身份，不隐式创建官网采集来源。
			result = tx.Create(&model.Vendor{ID: r.Key, Name: r.Merchant, Host: r.Host, Manual: true})
		case "promote":
			// 升为人工商家后不再受无活动自动清理规则影响。
			result = tx.Model(&model.Vendor{}).Where("id = ?", r.Key).Update("manual", true)
		case "vendor":
			// 同步推进名下活动版本，避免快速停用再启用后仍采纳旧复查结果。
			result = tx.Model(&model.Vendor{}).Where("id = ?", r.Key).Update("disabled", r.Disabled)
			if result.Error == nil && result.RowsAffected > 0 {
				if err := tx.Model(&model.Campaign{}).Where("merchant_id = ?", r.Key).Update("revision", gorm.Expr("revision + 1")).Error; err != nil {
					return err
				}
			}
		case "create":
			// 人工活动要求已有且启用的商家，使用独立键与最高证据等级，复用套餐落库流程。
			var v model.Vendor
			if err := tx.Where("id = ?", r.Key).Take(&v).Error; err != nil {
				return err
			}
			if v.Disabled {
				return errors.New("vendor disabled")
			}
			key := fmt.Sprintf("manual:%d", now.UnixNano())
			o := model.Offer{Key: key, PlanKey: key, MerchantID: v.ID, Merchant: v.Name, Terms: model.OfferTerms{Plan: r.Title, Coupon: r.Coupon, Conditions: r.Conditions, PurchaseURL: r.URL}, ChangedAt: now, OffersSeenAt: now, Availability: "unknown", EvidenceRank: 4}
			if err := s.saveOffer(tx, model.OfferWithEvidence{CampaignKey: key, Title: r.Title, Record: o, Evidence: model.SourceEvidence{Key: key, Kind: "manual", Name: v.Name, URL: r.URL, SeenAt: now, Quote: r.Conditions}}); err != nil {
				return err
			}
			target = key
		default:
			// 其余操作都以活动 ID 定位，审计目标不再使用来源或商家键。
			if r.ID == 0 {
				return gorm.ErrRecordNotFound
			}
			var c model.Campaign
			if err := tx.First(&c, r.ID).Error; err != nil {
				return err
			}
			target = strconv.FormatUint(uint64(r.ID), 10)
			switch r.Action {
			case "remove":
				// 人工下架直接终止库存追踪，保留活动记录以阻止同一活动被重复发现后自动复活。
				c.State = model.Removed
				c.TrackStock = false
				c.Reason = "人工下架"
			case "restore":
				// 已明确到期的活动不可恢复。其余重开后清除旧核验标记，并按现有库存决定可见性。
				if c.ExpiresAt != nil && !c.ExpiresAt.After(now) {
					return errors.New("expired")
				}
				c.State = model.Active
				c.Confirmed = now
				c.Changed = now
				c.NextCheck = now
				c.Reason = "人工恢复"
				c.Verified = nil
				c.Method = ""
				if err := refreshStock(tx, &c); err != nil {
					return err
				}
			case "check":
				// 只提前到期时间；实际组批、占用和证据校验仍走定时复查。
				if c.Terminal() {
					return errors.New("tracking stopped")
				}
				c.NextCheck = now
			case "edit":
				// 活动标题独立保存，非空的通用条件同步到该活动的所有套餐。
				c.Title = r.Title
				c.Changed = now
				if r.Conditions != "" {
					if err := tx.Model(&model.Offer{}).Where("campaign_id = ?", c.ID).Update("conditions", r.Conditions).Error; err != nil {
						return err
					}
				}
			default:
				return errors.New("invalid operation")
			}
			// 每次人工操作都让旧版本的在途复查作废，即使只是要求重新检查。
			c.Revision++
			result = tx.Save(&c)
		}
		// 按键更新必须实际命中记录；人工创建的错误已由 saveOffer 直接返回。
		if result != nil {
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected == 0 {
				return gorm.ErrRecordNotFound
			}
		}
		if r.Action == "remove" {
			if err := cleanup(tx); err != nil {
				return err
			}
		}
		// 审计与业务同事务提交，去掉可能带有跟踪或结算参数的链接。
		r.URL = ""
		detail, _ := json.Marshal(r)
		return tx.Create(&model.Audit{Actor: actor, Action: r.Action, Target: target, Detail: string(detail)}).Error
	})
}
