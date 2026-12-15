package store

import (
	"context"
	"errors"
	"time"

	"VPSBenchmarkBackend/internal/deals/model"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

/*
GetSourceProgress
@Description 按来源读取游标和开关，新来源返回带 ID 的初始进度。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param ctx context.Context 请求上下文和取消信号
@Param sourceID string 来源标识
@Return state model.SourceProgress 来源进度
@Return err error 失败原因，成功为 nil
*/
func (s *Store) GetSourceProgress(ctx context.Context, sourceID string) (model.SourceProgress, error) {
	state := model.SourceProgress{SourceID: sourceID}
	err := s.db.WithContext(ctx).First(&state, "source_id = ?", sourceID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return state, nil
	}
	return state, err
}

/*
SaveSourceProgress
@Description 只写采集相关字段，保留管理员开关和并发累计的用量。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param ctx context.Context 请求上下文和取消信号
@Param state model.SourceProgress 待更新的来源运行状态
@Return err error 失败原因，成功为 nil
*/
func (s *Store) SaveSourceProgress(ctx context.Context, state model.SourceProgress) error {
	// 只写轮询负责的字段，不覆盖管理员开关或对账并发累计的模型用量。
	return s.db.WithContext(ctx).Clauses(clause.OnConflict{DoUpdates: clause.AssignmentColumns([]string{"cursor", "next_poll", "failures", "empty_polls", "problem", "last_success", "last_alert"})}).Create(&state).Error
}

/*
ScheduleDiscovery
@Description 官网轮询只更新下次调度时间，健康状态由任务对账更新。
@Create ShirakawaTyu 2026-12-13
@Param ctx context.Context 本轮采集上下文
@Param state model.SourceProgress 官网来源及下次轮询时间
@Return err error 进度写入错误
*/
func (s *Store) ScheduleDiscovery(ctx context.Context, state model.SourceProgress) error {
	return s.db.WithContext(ctx).Clauses(clause.OnConflict{DoUpdates: clause.AssignmentColumns([]string{"next_poll"})}).Create(&state).Error
}

/*
Backlogged
@Description 检查指定来源是否仍有早于阈值的未处理版本。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param ctx context.Context 请求上下文和取消信号
@Param id string 待查询的标识
@Param cutoff time.Time 截止时间
@Return backlog bool 是否存在积压候选
*/
func (s *Store) Backlogged(ctx context.Context, id string, cutoff time.Time) bool {
	var n int64
	return s.db.WithContext(ctx).Model(&model.Candidate{}).Where("source_id = ? AND processed_hash <> hash AND collected_at < ?", id, cutoff).Count(&n).Error == nil && n > 0
}

/*
GetCandidate
@Description 按去重键查找上一版候选，首次采集返回空值。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param ctx context.Context 请求上下文和取消信号
@Param key string 候选去重键
@Return candidate model.Candidate 上一版候选，未找到时为零值
@Return err error 失败原因，成功为 nil
*/
func (s *Store) GetCandidate(ctx context.Context, key string) (model.Candidate, error) {
	var candidate model.Candidate
	err := s.db.WithContext(ctx).First(&candidate, "key = ?", key).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return candidate, nil
	}
	return candidate, err
}

/*
BackfillFeedURLs
@Description 按历史原文地址补齐 RSS 去重键，不覆盖候选内容和处理进度。
@Create OpenCode 2026-12-15
@Param ctx context.Context 启动上下文
@Param ids []string 历史订阅来源
@Param canonical func(string) string 与首次入池相同的地址规范化函数
@Return err error 读取或写入错误
*/
func (s *Store) BackfillFeedURLs(ctx context.Context, ids []string, canonical func(string) string) error {
	if len(ids) == 0 {
		return nil
	}
	// 旧订阅可能有多个主题键指向相同 URL，保留最早一条作为去重依据。
	var rows []struct {
		Key string // 历史候选键
		URL string // 订阅原帖地址
	}
	db := s.db.WithContext(ctx)
	if err := db.Model(&model.Candidate{}).Select("key, json_extract(document, '$.url') AS url").
		Where("source_id IN ? AND feed_url IS NULL", ids).Order("collected_at, key").Scan(&rows).Error; err != nil || len(rows) == 0 {
		return err
	}
	return db.Transaction(func(tx *gorm.DB) error {
		for _, row := range rows {
			if link := canonical(row.URL); link != "" {
				if err := tx.Exec("UPDATE OR IGNORE deals_candidates SET feed_url=? WHERE key=?", link, row.Key).Error; err != nil {
					return err
				}
			}
		}
		return nil
	})
}

/*
SaveCandidate
@Description 对可编辑来源仅在内容变化时重置重试时间。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param ctx context.Context 请求上下文和取消信号
@Param candidate model.Candidate 当前候选及其内容版本
@Return err error 失败原因，成功为 nil
@Modify description 刷新图片快照时间时保留未变内容的重试与发布状态。
*/
func (s *Store) SaveCandidate(ctx context.Context, candidate model.Candidate) error {
	// 同一订阅 ID 或同一规范原帖地址，多个来源并发到达也只允许首次写入。
	if candidate.FeedURL != nil {
		return s.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&candidate).Error
	}
	// 采集端只写所见版本 Hash。ProcessedHash 由发布事务推进，不能被并发采集的旧快照回写。
	updates := clause.AssignmentColumns([]string{
		"source_id", "item_id", "title", "author", "published_at", "document",
		"preview_hash", "hash", "images_read_at",
	})
	// 同帖可能由不同订阅同时发现，最终以写入时的数据库版本决定是否重置排队时间。
	updates = append(updates,
		clause.Assignment{Column: clause.Column{Name: "collected_at"}, Value: gorm.Expr(
			"CASE WHEN deals_candidates.hash = excluded.hash THEN deals_candidates.collected_at ELSE excluded.collected_at END")},
		clause.Assignment{Column: clause.Column{Name: "retry_after"}, Value: gorm.Expr(
			"CASE WHEN deals_candidates.hash = excluded.hash THEN deals_candidates.retry_after ELSE ? END", time.Time{})},
		clause.Assignment{Column: clause.Column{Name: "retry_failures"}, Value: gorm.Expr(
			"CASE WHEN deals_candidates.hash = excluded.hash THEN deals_candidates.retry_failures ELSE 0 END")},
		clause.Assignment{Column: clause.Column{Name: "retry_mode"}, Value: gorm.Expr(
			"CASE WHEN deals_candidates.hash = excluded.hash THEN deals_candidates.retry_mode ELSE '' END")},
	)
	return s.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "key"}}, DoUpdates: updates,
	}).Create(&candidate).Error
}

/*
ListPendingCandidates
@Description 按上新截止点和重试时间取一批尚未处理的候选。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param ctx context.Context 请求上下文和取消信号
@Param cutoff time.Time 截止时间
@Param now time.Time 本轮处理时间
@Param limit int 本批数量上限
@Return candidates []model.Candidate 可继续处理的候选批次
@Return err error 失败原因，成功为 nil
@Modify description 查询前排除在途正式任务已占用的候选。
*/
func (s *Store) ListPendingCandidates(ctx context.Context, cutoff, now time.Time, limit int) ([]model.Candidate, error) {
	// 先排除停用来源、停用商家的绑定来源和已占用候选，再分页；重新启用无需等候退避。
	var candidates []model.Candidate
	err := s.db.WithContext(ctx).
		Where("processed_hash <> hash AND collected_at <= ? AND retry_after <= ?", cutoff, now.UTC()).
		Where("retry_mode <> ?", model.RetryBlocked).
		Where(`source_id NOT IN (
			SELECT source_id FROM deals_source_progress WHERE disabled
			UNION ALL SELECT binding.value FROM deals_vendors v, json_each(v.sources) binding WHERE v.disabled
		)`).
		Where("key NOT IN (?)", s.db.Model(&model.TaskClaim{}).Select("key")).
		Order("collected_at, published_at DESC, key").Limit(limit).Find(&candidates).Error
	return candidates, err
}

/*
ScheduleRetry
@Description 为同一内容版本设置下次重试时间，不影响后续更新。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param ctx context.Context 请求上下文和取消信号
@Param candidate model.Candidate 当前候选及其内容版本
@Param now time.Time 本次失败时间
@Return err error 失败原因，成功为 nil
*/
func (s *Store) ScheduleRetry(ctx context.Context, candidate model.Candidate, now time.Time) error {
	// 失败只推迟当前版本；若来源已换价，新版本无需继承旧结果的退避。
	delay := min(15*time.Minute<<min(candidate.RetryFailures, 7), 24*time.Hour)
	return s.db.WithContext(ctx).Model(&model.Candidate{}).
		Where("key = ? AND hash = ?", candidate.Key, candidate.Hash).
		Updates(map[string]any{"retry_after": now.Add(delay), "retry_failures": candidate.RetryFailures + 1, "retry_mode": candidate.RetryMode}).Error
}

/*
Cutoff
@Description 持久化上新批次边界，让重启和跨分钟续跑使用同一个截止点。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param ctx context.Context 请求上下文和取消信号
@Param now time.Time 本轮处理时间
@Param interval time.Duration 上新周期
@Return cutoff time.Time 当前批次截止时间
@Return err error 失败原因，成功为 nil
*/
func (s *Store) Cutoff(ctx context.Context, now time.Time, interval time.Duration) (time.Time, error) {
	db := s.db.WithContext(ctx)
	b := model.Schedule{ID: "publish"}
	if err := db.Limit(1).Find(&b, "id = ?", b.ID).Error; err != nil {
		return time.Time{}, err
	}
	// 周期内复用同一水位，分钟调度可逐批清理积压，但不会提前接纳新采集的条目。
	if !now.Before(b.Cutoff.Add(interval)) {
		b.Cutoff = now.UTC()
		if err := db.Save(&b).Error; err != nil {
			return time.Time{}, err
		}
	}
	return b.Cutoff, nil
}

/*
tokenDay
@Description 按 UTC 日期构造当日模型用量记录键。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Return key string UTC 用量索引键
*/
func tokenDay() string { return "usage:" + time.Now().UTC().Format(time.DateOnly) }

/*
OverBudget
@Description 判断当前 UTC 日的模型用量是否已达到上限。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param ctx context.Context 请求上下文和取消信号
@Param limit int 每日模型 token 上限
@Return exhausted bool 是否已用尽预算
*/
func (s *Store) OverBudget(ctx context.Context, limit int) bool {
	// 预算读取失败时暂停新任务，避免统计异常期间放开限额。
	var row model.Schedule
	return s.db.WithContext(ctx).Where("id = ?", tokenDay()).Limit(1).Find(&row).Error != nil || row.Tokens >= int64(limit)
}

/*
usage
@Description 按实际推理次数和 token 增量计费。
@Create OpenCode 2026-12-12
@Param ctx context.Context 记账上下文
@Param id string 来源标识
@Param action string 操作类型
@Param tokens int 新增 token
@Param calls int 新增推理次数
@Param failed bool 是否失败
@Return err error 写入错误
*/
func (s *Store) usage(ctx context.Context, id, action string, tokens, calls int, failed bool) error {
	return s.db.WithContext(ctx).Transaction(func(db *gorm.DB) error {
		// 来源维度累计调用和失败次数，按任务类别拆分；全局预算则按 UTC 日期汇总 token。
		updates := map[string]any{"tokens": gorm.Expr("coalesce(tokens,0) + ?", tokens), "calls": gorm.Expr("coalesce(calls,0) + ?", calls)}
		if column := map[string]string{"extract": "extract_calls", "review": "review_calls"}[action]; column != "" {
			updates[column] = gorm.Expr("coalesce("+column+",0) + ?", calls)
		}
		if failed {
			updates["model_errors"] = gorm.Expr("coalesce(model_errors,0) + 1")
		}
		if err := db.Model(&model.SourceProgress{}).Where("source_id = ?", id).Updates(updates).Error; err != nil {
			return err
		}
		return db.Clauses(clause.OnConflict{DoUpdates: clause.Assignments(map[string]any{"tokens": gorm.Expr("tokens + ?", tokens)})}).Create(&model.Schedule{ID: tokenDay(), Tokens: int64(tokens)}).Error
	})
}
