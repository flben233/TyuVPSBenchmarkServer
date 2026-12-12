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
	return s.db.WithContext(ctx).Clauses(clause.OnConflict{DoUpdates: clause.AssignmentColumns([]string{"cursor", "next_poll", "failures", "empty_polls", "problem", "last_success", "last_alert"})}).Create(&state).Error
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
SaveCandidate
@Description 内容变化才重置重试时间和断点，防止摘要覆盖已读取的首帖。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param ctx context.Context 请求上下文和取消信号
@Param candidate model.Candidate 当前候选及其内容版本
@Return err error 失败原因，成功为 nil
@Modify description 刷新图片快照时间时保留未变内容的重试与发布状态。
*/
func (s *Store) SaveCandidate(ctx context.Context, candidate model.Candidate) error {
	updates := clause.AssignmentColumns([]string{
		"source_id", "item_id", "title", "author", "published_at", "document",
		"preview_hash", "hash", "article_read_at", "article_tried_at", "images_read_at",
	})
	updates = append(updates,
		clause.Assignment{Column: clause.Column{Name: "resume"}, Value: gorm.Expr("CASE WHEN deals_candidates.hash = excluded.hash THEN deals_candidates.resume ELSE NULL END")},
		clause.Assignment{Column: clause.Column{Name: "collected_at"}, Value: gorm.Expr(
			"CASE WHEN deals_candidates.hash = excluded.hash THEN deals_candidates.collected_at ELSE excluded.collected_at END")},
		clause.Assignment{Column: clause.Column{Name: "retry_after"}, Value: gorm.Expr(
			"CASE WHEN deals_candidates.hash = excluded.hash THEN deals_candidates.retry_after ELSE excluded.retry_after END")},
	)
	return s.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "key"}},
		DoUpdates: updates,
		Where: clause.Where{Exprs: []clause.Expression{gorm.Expr(
			"(deals_candidates.article_read_at = ? OR excluded.article_read_at <> ?)", time.Time{}, time.Time{},
		)}},
	}).Create(&candidate).Error
}

/*
Checkpoint
@Description 仅为尚未发布且内容版本仍一致的候选保存多轮提取进度。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param ctx context.Context 请求上下文和取消信号
@Param c model.Candidate 当前候选及其内容版本
@Param data []byte 序列化的提取断点
@Return err error 失败原因，成功为 nil
*/
func (s *Store) Checkpoint(ctx context.Context, c model.Candidate, data []byte) error {
	return s.db.WithContext(ctx).Model(&model.Candidate{}).Where("key = ? AND hash = ? AND processed_hash <> hash", c.Key, c.Hash).Update("resume", data).Error
}

/*
MarkArticleTried
@Description 只更新尝试时间，避免读取失败时覆盖上次有效正文。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param ctx context.Context 请求上下文和取消信号
@Param candidate model.Candidate 当前候选及其内容版本
@Param at time.Time 正文尝试时间
@Return err error 失败原因，成功为 nil
*/
func (s *Store) MarkArticleTried(ctx context.Context, candidate model.Candidate, at time.Time) error {
	return s.db.WithContext(ctx).Model(&model.Candidate{}).
		Where("key = ? AND hash = ?", candidate.Key, candidate.Hash).
		Update("article_tried_at", at).Error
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
	var candidates []model.Candidate
	err := s.db.WithContext(ctx).
		Where("processed_hash <> hash AND collected_at <= ? AND retry_after <= ?", cutoff, now.UTC()).
		Where("key NOT IN (?)", s.db.Model(&model.TaskClaim{}).Select("key").Where("shadow = false")).
		Order("collected_at, published_at DESC, key").Limit(limit).Find(&candidates).Error
	return candidates, err
}

/*
ScheduleRetry
@Description 为同一内容版本设置下次重试时间，不影响后续更新。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param ctx context.Context 请求上下文和取消信号
@Param candidate model.Candidate 当前候选及其内容版本
@Param retryAfter time.Time 最早重试时间
@Return err error 失败原因，成功为 nil
*/
func (s *Store) ScheduleRetry(ctx context.Context, candidate model.Candidate, retryAfter time.Time) error {
	return s.db.WithContext(ctx).Model(&model.Candidate{}).
		Where("key = ? AND hash = ?", candidate.Key, candidate.Hash).
		Update("retry_after", retryAfter).Error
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
	var row model.Schedule
	return s.db.WithContext(ctx).Where("id = ?", tokenDay()).Limit(1).Find(&row).Error != nil || row.Tokens >= int64(limit)
}

/*
Usage
@Description 同一事务中累计来源调用指标和每日 token 用量。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param ctx context.Context 请求上下文和取消信号
@Param id string 待查询的标识
@Param action string 调用的操作名称
@Param tokens int 本次模型消耗的 token 数
@Param failed bool 本次调用是否失败
@Return err error 失败原因，成功为 nil
@Modify description 单次推理与异步任务共用增量记账。
*/
func (s *Store) Usage(ctx context.Context, id, action string, tokens int, failed bool) error {
	return s.usage(ctx, id, action, tokens, 1, failed)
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
		updates := map[string]any{"tokens": gorm.Expr("coalesce(tokens,0) + ?", tokens), "calls": gorm.Expr("coalesce(calls,0) + ?", calls)}
		if column := map[string]string{"screen": "screen_calls", "extract": "extract_calls", "review": "review_calls"}[action]; column != "" {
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
