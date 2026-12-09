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
	return s.db.WithContext(ctx).Clauses(clause.OnConflict{UpdateAll: true}).Create(&state).Error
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

func (s *Store) GetLatestBatch(ctx context.Context) (model.PublishBatch, error) {
	var batch model.PublishBatch
	err := s.db.WithContext(ctx).Order("day DESC").First(&batch).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return batch, nil
	}
	return batch, err
}

func (s *Store) OpenBatch(ctx context.Context, next model.PublishBatch) (model.PublishBatch, error) {
	db := s.db.WithContext(ctx)
	if err := db.Clauses(clause.OnConflict{DoNothing: true}).Create(&next).Error; err != nil {
		return model.PublishBatch{}, err
	}
	var batch model.PublishBatch
	err := db.First(&batch, "day = ?", next.Day).Error
	return batch, err
}
