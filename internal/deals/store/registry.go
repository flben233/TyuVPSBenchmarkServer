package store

import (
	"context"
	"fmt"
	"time"

	"VPSBenchmarkBackend/internal/common"
	"VPSBenchmarkBackend/internal/deals/model"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

/*
Registry
@Description 返回唯一生效的配置。新库没有配置时返回空字符串。
@Create OpenCode 2026-12-12 20:11:26
@Param ctx context.Context 请求上下文和取消信号
@Return content string 生效清单 JSON，新库为空字符串
@Return err error 失败原因，成功为 nil
*/
func (s *Store) Registry(ctx context.Context) (string, error) {
	var row model.SourceRegistry
	err := s.db.WithContext(ctx).Where("id = ?", 1).Limit(1).Find(&row).Error
	return row.Content, err
}

// RegistryUpdate 将同一次清单替换涉及的配置、域名归属和重采范围一起提交。
type RegistryUpdate struct {
	Content          string            // 已校验的完整清单 JSON
	Vendors          []model.Vendor    // 要写入注册表的人工商家
	Owners           map[string]string // 主域名和附加域名对应的商家 ID
	Reset            []string          // 已删除或需重新采集的来源 ID
	ResetCheckpoints bool              // 旧链接的官网归属已变化，不再信任之前的下钻结果
	SourceCount      int               // 审计日志中的来源数量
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
		for _, v := range existing {
			if owner := update.Owners[v.Host]; owner != "" && owner != v.ID {
				return &common.InvalidParamError{Message: fmt.Sprintf("域名 %s 已登记给商家 %s", v.Host, v.ID)}
			}
			byID[v.ID] = v.Host
		}
		for _, v := range update.Vendors {
			if byID[v.ID] != "" && byID[v.ID] != v.Host {
				return &common.InvalidParamError{Message: fmt.Sprintf("商家 %s 的 ID 或官网域名与注册表冲突", v.ID)}
			}
			upsert := clause.OnConflict{Columns: []clause.Column{{Name: "id"}}, DoUpdates: clause.AssignmentColumns([]string{"name", "manual"})}
			if err := tx.Clauses(upsert).Create(&v).Error; err != nil {
				return err
			}
		}
		if len(update.Reset) > 0 {
			if err := tx.Where("source_id IN ?", update.Reset).Delete(&model.Candidate{}).Error; err != nil {
				return err
			}
			// 保留停用开关和累计用量，重新发现变更来源的条目。
			if err := tx.Model(&model.SourceProgress{}).Where("source_id IN ?", update.Reset).Updates(map[string]any{
				"next_poll": time.Time{}, "cursor": "", "failures": 0, "empty_polls": 0, "problem": "", "last_alert": nil, "last_success": nil, "last_discovery": nil,
			}).Error; err != nil {
				return err
			}
		}
		// 社区来源可以跨商家跟进。撤销域名授权后允许从原候选重试，但不能重放旧的官网证据。
		if update.ResetCheckpoints {
			if err := tx.Model(&model.Candidate{}).Where("resume IS NOT NULL").Update("resume", nil).Error; err != nil {
				return err
			}
		}
		if err := tx.Save(&model.SourceRegistry{ID: 1, Content: update.Content}).Error; err != nil {
			return err
		}
		if actor == 0 {
			return nil
		}
		return tx.Create(&model.Audit{Actor: actor, Action: "import", Target: "sources.json", Detail: fmt.Sprintf("%d 个商家，%d 个来源", len(update.Vendors), update.SourceCount)}).Error
	})
}
