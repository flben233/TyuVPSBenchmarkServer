package store

import (
	"context"
	"fmt"
	"time"

	"VPSBenchmarkBackend/internal/common"
	"VPSBenchmarkBackend/internal/deals/model"
	"VPSBenchmarkBackend/internal/deals/request"
	reports "VPSBenchmarkBackend/internal/report/store"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

/*
Registry
@Description 返回唯一生效的配置。新库没有配置时返回空字符串。
@Create OpenCode 2026-12-12 20:11:26
@Param ctx context.Context 请求上下文和取消信号
@Return row model.SourceRegistry 生效清单及运行设置
@Return err error 失败原因，成功为 nil
*/
func (s *Store) Registry(ctx context.Context) (model.SourceRegistry, error) {
	var row model.SourceRegistry
	err := s.db.WithContext(ctx).Where("id = ?", 1).Limit(1).Find(&row).Error
	return row, err
}

// RegistryUpdate 将同一次清单替换涉及的配置、域名归属和重采范围一起提交。
type RegistryUpdate struct {
	Content     string            // 已校验的完整清单 JSON
	Vendors     []model.Vendor    // 要写入注册表的人工商家
	Owners      map[string]string // 主域名和附加域名对应的商家 ID
	Reset       []string          // 已删除或需重新采集的来源 ID
	SourceCount int               // 审计日志中的来源数量
}

/*
EnableSource
@Description 恢复已回收的来源商家与启用开关，保留已有档案和禁用状态。
@Create OpenCode 2026-12-13
@Param ctx context.Context 操作上下文
@Param actor int64 操作人 ID
@Param r request.Manage 启用动作
@Param v model.Vendor 缺失时使用的商家资料
@Return err error 事务失败原因
*/
func (s *Store) EnableSource(ctx context.Context, actor int64, r request.Manage, v model.Vendor) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "id"}}, DoNothing: true}).Create(&v).Error; err != nil {
			return err
		}
		if err := reports.SyncMerchants(tx, "", ""); err != nil {
			return err
		}
		scoped := *s
		scoped.db = tx
		return scoped.Manage(ctx, actor, r)
	})
}

/*
ReplaceRegistry
@Description 原子替换配置、同步人工商家并记录操作。旧候选不能套用新来源的授权域名和工作流。
@Create OpenCode 2026-12-12 20:11:26
@Param ctx context.Context 请求上下文和取消信号
@Param actor int64 已认证的操作人 ID
@Param update RegistryUpdate 清单及需要同步的注册表和候选范围
@Return err error 失败原因，成功为 nil
*/
func (s *Store) ReplaceRegistry(ctx context.Context, actor int64, update RegistryUpdate) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// 不能将已有活动的商家 ID 重新绑定到另一个官网，或占用手动/AI 登记的域名。
		var existing []model.Vendor
		if err := tx.Find(&existing).Error; err != nil {
			return err
		}
		byID := map[string]string{}
		// 先对照全部已登记主域名，连新清单的附加域名也不能占用其他商家的主域名。
		for _, v := range existing {
			if owner := update.Owners[v.Host]; owner != "" && owner != v.ID {
				return &common.InvalidParamError{Message: fmt.Sprintf("域名 %s 已登记给商家 %s", v.Host, v.ID)}
			}
			byID[v.ID] = v.Host
		}
		// 只替换来源绑定，不清除独立的人工档案。
		if err := tx.Model(&model.Vendor{}).Where("sources IS NOT NULL").Update("sources", nil).Error; err != nil {
			return err
		}
		for _, v := range update.Vendors {
			if byID[v.ID] != "" && byID[v.ID] != v.Host {
				return &common.InvalidParamError{Message: fmt.Sprintf("商家 %s 的 ID 或官网域名与注册表冲突", v.ID)}
			}
			// Disabled 只允许后台修改，迁移时保留已存在的运行状态。
			upsert := clause.OnConflict{Columns: []clause.Column{{Name: "id"}}, DoUpdates: clause.AssignmentColumns([]string{
				"name", "manual", "managed", "hosts", "aliases", "forum_accounts", "affiliate", "product_params", "public_params", "sources",
			})}
			if err := tx.Clauses(upsert).Create(&v).Error; err != nil {
				return err
			}
		}
		if err := reports.SyncMerchants(tx, "", ""); err != nil {
			return err
		}
		// 旧规则采集的候选不能交给新工作流；在途任务由 syncOne 复核版本并释放占用。
		if len(update.Reset) > 0 {
			// 已处理的 RSS 记录兼作跨订阅去重依据，重新导入不能使其再次发布。
			if err := tx.Where("source_id IN ? AND (feed_url IS NULL OR processed_hash <> hash)", update.Reset).Delete(&model.Candidate{}).Error; err != nil {
				return err
			}
			// 保留停用开关和累计用量，重新发现变更来源的条目。
			if err := tx.Model(&model.SourceProgress{}).Where("source_id IN ?", update.Reset).Updates(map[string]any{
				"next_poll": time.Time{}, "cursor": "", "failures": 0, "empty_polls": 0, "problem": "", "last_alert": nil, "last_success": nil, "last_discovery": nil,
			}).Error; err != nil {
				return err
			}
		}
		// ID=1 只存来源清单，替换 JSON 时保留独立的推理强度设置。
		upsert := clause.OnConflict{Columns: []clause.Column{{Name: "id"}}, DoUpdates: clause.AssignmentColumns([]string{"content", "updated_at"})}
		if err := tx.Clauses(upsert).Create(&model.SourceRegistry{ID: 1, Content: update.Content}).Error; err != nil {
			return err
		}
		// 预览和测试注入初始配置时没有管理员，不写人工操作日志。
		if actor == 0 {
			return nil
		}
		return tx.Create(&model.Audit{Actor: actor, Action: "import", Target: "sources.json", Detail: fmt.Sprintf("%d 个商家，%d 个来源", len(update.Vendors), update.SourceCount)}).Error
	})
}

/*
ImportVendors
@Description 在一个事务中批量保存导入的商家，同步活动展示名、推进修订号并写入一次审计。
@Create OpenCode 2026-12-29
@Param ctx context.Context 操作上下文
@Param actor int64 执行导入的管理员 ID
@Param vendors []model.Vendor 已校验的新增或更新商家
@Param created int 新增商家数量
@Param updated int 更新商家数量
@Return err error 事务失败原因
*/
func (s *Store) ImportVendors(ctx context.Context, actor int64, vendors []model.Vendor, created, updated int) error {
	if len(vendors) == 0 {
		return nil
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, v := range vendors {
			// Save 保留调用方加载的完整档案，只更新本次导入涉及的列和标记。
			if err := tx.Save(&v).Error; err != nil {
				return err
			}
			if err := tx.Model(&model.Offer{}).Where("merchant_id = ?", v.ID).Update("merchant", v.Name).Error; err != nil {
				return err
			}
			// 与单商家编辑一致，任何档案变更都推进活动修订号，使旧复查结果失效。
			changes := map[string]any{"merchant": v.Name, "revision": gorm.Expr("revision + 1")}
			if err := tx.Model(&model.Campaign{}).Where("merchant_id = ?", v.ID).Updates(changes).Error; err != nil {
				return err
			}
		}
		if err := reports.SyncMerchants(tx, "", ""); err != nil {
			return err
		}
		if actor == 0 {
			return nil
		}
		return tx.Create(&model.Audit{Actor: actor, Action: "import", Target: "merchants.json",
			Detail: fmt.Sprintf("新增 %d 个，更新 %d 个", created, updated)}).Error
	})
}

/*
MarkVendorsMigrated
@Description 所有历史关联提交成功后才设置标志，中断时仍可幂等重跑。
@Create OpenCode 2026-12-14
@Param ctx context.Context 启动上下文
@Return err error 标记失败原因
*/
func (s *Store) MarkVendorsMigrated(ctx context.Context) error {
	return s.db.WithContext(ctx).Model(&model.SourceRegistry{}).Where("id = ?", 1).UpdateColumn("vendors_migrated", true).Error
}

/*
LegacyOffers
@Description 仅读取仍在追踪且没有商家档案的名称键及购买入口；同键历史链接也用于排除歧义。
@Create OpenCode 2026-12-14
@Param ctx context.Context 启动上下文
@Return rows []model.Offer 去重后的旧身份与链接
@Return err error 查询错误
*/
func (s *Store) LegacyOffers(ctx context.Context) (rows []model.Offer, err error) {
	db := s.db.WithContext(ctx)
	live := db.Model(&model.Campaign{}).Select("merchant_id").
		Where("(state IN ? OR track_stock) AND merchant_id NOT LIKE 'auto:%'", []string{model.Active, model.Hidden, model.Stock}).
		Where("merchant_id NOT IN (?)", db.Model(&model.Vendor{}).Select("id"))
	err = db.Model(&model.Offer{}).Distinct("merchant_id", "merchant", "purchase_url").
		Where("merchant_id IN (?) AND purchase_url <> ''", live).Order("merchant_id, purchase_url").Find(&rows).Error
	return
}

/*
SaveVendor
@Description 原子更新商家、历史展示名和价格比较键，保留活动、套餐及价格点原 ID。
@Create OpenCode 2026-12-13
@Param ctx context.Context 操作上下文
@Param actor int64 操作人
@Param action string 管理动作
@Param v model.Vendor 校验后的完整商家档案
@Param from string 被合并商家 ID，非合并时为空
@Return err error 写入失败原因
*/
func (s *Store) SaveVendor(ctx context.Context, actor int64, action string, v model.Vendor, from string) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		ids := []string{v.ID}
		if from != "" {
			ids = append(ids, from)
			// 比较键是 JSON 数组，只替换首个商家 ID，不改变当时的套餐口径。
			if err := tx.Model(&model.PricePoint{}).Where(`json_valid(comparison) AND json_extract(comparison, '$[0]') = ?`, from).
				Update("comparison", gorm.Expr(`json_set(comparison, '$[0]', ?)`, v.ID)).Error; err != nil {
				return err
			}
			// 启动补关联的旧键没有商家档案，不能借此删除或覆盖已登记的商家。
			if action == "merge" {
				if err := tx.Where("id = ?", from).Delete(&model.Vendor{}).Error; err != nil {
					return err
				}
			}
		}
		if action == "backfill" {
			// 既有档案只补历史键；不改人工资料、授权、禁用状态和目标活动版本。
			ids = []string{from}
			if err := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "id"}},
				DoUpdates: clause.AssignmentColumns([]string{"previous_ids"})}).Create(&v).Error; err != nil {
				return err
			}
		} else if err := tx.Save(&v).Error; err != nil {
			return err
		}
		// 推进修订号，拒绝仍在使用合并前身份的复查结果。
		changes := map[string]any{"merchant_id": v.ID, "merchant": v.Name}
		if err := tx.Model(&model.Offer{}).Where("merchant_id IN ?", ids).Updates(changes).Error; err != nil {
			return err
		}
		changes["revision"] = gorm.Expr("revision + 1")
		if err := tx.Model(&model.Campaign{}).Where("merchant_id IN ?", ids).Updates(changes).Error; err != nil {
			return err
		}
		if err := reports.SyncMerchants(tx, from, v.ID); err != nil {
			return err
		}
		if actor == 0 {
			return nil
		}
		return tx.Create(&model.Audit{Actor: actor, Action: action, Target: v.ID, Detail: from}).Error
	})
}
