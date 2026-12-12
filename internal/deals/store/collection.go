package store

import (
	"context"
	"errors"
	"time"

	"VPSBenchmarkBackend/internal/deals/model"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func (s *Store) GetSourceProgress(ctx context.Context, sourceID string) (model.SourceProgress, error) {
	state := model.SourceProgress{SourceID: sourceID}
	err := s.db.WithContext(ctx).First(&state, "source_id = ?", sourceID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return state, nil
	}
	return state, err
}

func (s *Store) SaveSourceProgress(ctx context.Context, state model.SourceProgress) error {
	return s.db.WithContext(ctx).Clauses(clause.OnConflict{DoUpdates: clause.AssignmentColumns([]string{"cursor", "next_poll", "failures", "empty_polls", "problem", "last_success", "last_alert"})}).Create(&state).Error
}

func (s *Store) Backlogged(ctx context.Context, id string, cutoff time.Time) bool {
	var n int64
	return s.db.WithContext(ctx).Model(&model.Candidate{}).Where("source_id = ? AND processed_hash <> hash AND collected_at < ?", id, cutoff).Count(&n).Error == nil && n > 0
}

func (s *Store) GetCandidate(ctx context.Context, key string) (model.Candidate, error) {
	var candidate model.Candidate
	err := s.db.WithContext(ctx).First(&candidate, "key = ?", key).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return candidate, nil
	}
	return candidate, err
}

func (s *Store) SaveCandidate(ctx context.Context, candidate model.Candidate) error {
	updates := clause.AssignmentColumns([]string{
		"source_id", "item_id", "title", "author", "published_at", "document",
		"preview_hash", "hash", "article_read_at", "article_tried_at",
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

func (s *Store) Checkpoint(ctx context.Context, c model.Candidate, data []byte) error {
	return s.db.WithContext(ctx).Model(&model.Candidate{}).Where("key = ? AND hash = ? AND processed_hash <> hash", c.Key, c.Hash).Update("resume", data).Error
}

func (s *Store) MarkArticleTried(ctx context.Context, candidate model.Candidate, at time.Time) error {
	return s.db.WithContext(ctx).Model(&model.Candidate{}).
		Where("key = ? AND hash = ?", candidate.Key, candidate.Hash).
		Update("article_tried_at", at).Error
}

func (s *Store) ListPendingCandidates(ctx context.Context, cutoff, now time.Time, limit int) ([]model.Candidate, error) {
	var candidates []model.Candidate
	err := s.db.WithContext(ctx).
		Where("processed_hash <> hash AND collected_at <= ? AND retry_after <= ?", cutoff, now.UTC()).
		Order("collected_at, published_at DESC, key").Limit(limit).Find(&candidates).Error
	return candidates, err
}

func (s *Store) ScheduleRetry(ctx context.Context, candidate model.Candidate, retryAfter time.Time) error {
	return s.db.WithContext(ctx).Model(&model.Candidate{}).
		Where("key = ? AND hash = ?", candidate.Key, candidate.Hash).
		Update("retry_after", retryAfter).Error
}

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

func tokenDay() string { return "usage:" + time.Now().UTC().Format(time.DateOnly) }
func (s *Store) OverBudget(ctx context.Context, limit int) bool {
	var row model.Schedule
	return s.db.WithContext(ctx).Where("id = ?", tokenDay()).Limit(1).Find(&row).Error != nil || row.Tokens >= int64(limit)
}
func (s *Store) Usage(ctx context.Context, id, action string, tokens int, failed bool) error {
	return s.db.WithContext(ctx).Transaction(func(db *gorm.DB) error {
		updates := map[string]any{"tokens": gorm.Expr("coalesce(tokens,0) + ?", tokens), "calls": gorm.Expr("coalesce(calls,0) + 1")}
		if column := map[string]string{"screen": "screen_calls", "extract": "extract_calls", "review": "review_calls"}[action]; column != "" {
			updates[column] = gorm.Expr("coalesce(" + column + ",0) + 1")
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
