package store

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"VPSBenchmarkBackend/internal/deals/model"
	"VPSBenchmarkBackend/internal/deals/request"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type Store struct {
	db *gorm.DB
}

func Open(db *gorm.DB) (*Store, error) {
	if err := db.AutoMigrate(&model.Candidate{}, &model.SourceProgress{}, &model.PublishBatch{}, &model.Offer{}, &model.SourceEvidence{}); err != nil {
		return nil, err
	}
	return &Store{db: db}, nil
}

func (s *Store) RefreshVerification(ctx context.Context, evidenceKey, documentHash string, now time.Time) error {
	db := s.db.WithContext(ctx)
	evidence := db.Model(&model.SourceEvidence{}).Select("deal_id").
		Where("key = ? AND document_hash = ?", evidenceKey, documentHash)
	return db.Model(&model.Offer{}).Where("id IN (?) AND verified_at < ?", evidence, now).
		Update("verified_at", now).Error
}

func (s *Store) Publish(ctx context.Context, candidate model.Candidate, offers []model.OfferWithEvidence) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var latest model.Candidate
		if err := tx.First(&latest, "key = ?", candidate.Key).Error; err != nil {
			return err
		}
		if latest.Hash != candidate.Hash || latest.ProcessedHash == candidate.Hash {
			return nil
		}
		for _, item := range offers {
			if err := storeOffer(tx, item); err != nil {
				return err
			}
		}
		return tx.Model(&model.Candidate{}).Where("key = ?", candidate.Key).
			Update("processed_hash", candidate.Hash).Error
	})
}

func storeOffer(tx *gorm.DB, item model.OfferWithEvidence) error {
	incoming := item.Record
	var current model.Offer
	query := tx.Where("key = ?", incoming.Key)
	if incoming.Key == "" {
		// A stock notice without billing terms is usable only when the product
		// identifies one listing. A notice for one region must not hide other plans.
		query = tx.Where("merchant_id = ? AND product_id = ?", incoming.MerchantID, incoming.ProductID)
		if incoming.Terms.Region != "" {
			query = query.Where("region = ?", incoming.Terms.Region)
		}
		var matches []model.Offer
		if err := query.Limit(2).Find(&matches).Error; err != nil {
			return err
		}
		if len(matches) != 1 {
			return nil
		}
		current = matches[0]
		query = tx.Where("id = ?", current.ID)
	}
	err := query.First(&current).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		var counterparts []model.Offer
		query := tx.Where("plan_key = ?", incoming.PlanKey)
		if incoming.ProductID != "" {
			query = query.Where("product_id = '' OR product_id = ?", incoming.ProductID)
		}
		if err := query.Limit(2).Find(&counterparts).Error; err != nil {
			return err
		}
		if len(counterparts) == 1 {
			current = counterparts[0]
		}
	} else if err != nil {
		return err
	}

	if current.ID == 0 {
		if incoming.Terms.Price == "" || model.IsInactive(incoming.Availability) {
			return nil
		}
		if err := tx.Create(&incoming).Error; err != nil {
			return err
		}
		current = incoming
	} else if incoming.EvidenceRank >= current.EvidenceRank &&
		!incoming.OffersSeenAt.Before(current.OffersSeenAt) {
		incoming.ID = current.ID
		incoming.Key = current.Key
		incoming.PlanKey = cmp.Or(incoming.PlanKey, current.PlanKey)
		incoming.ProductID = cmp.Or(incoming.ProductID, current.ProductID)
		incoming.Terms.PurchaseURL = cmp.Or(incoming.Terms.PurchaseURL, current.Terms.PurchaseURL)
		if incoming.ExpiresAt == nil {
			incoming.ExpiresAt = current.ExpiresAt
		}
		if current.Availability != "" && incoming.Availability == "unknown" {
			incoming.Availability = current.Availability
		}
		if incoming.Terms.Price == "" {
			incoming.Terms = current.Terms
		}
		if sameOffer(current, incoming) {
			incoming.ChangedAt = current.ChangedAt
		}
		if err := tx.Save(&incoming).Error; err != nil {
			return err
		}
	}
	item.Evidence.DealID = current.ID
	return tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&item.Evidence).Error
}

func sameOffer(a, b model.Offer) bool {
	return a.Terms.Price == b.Terms.Price &&
		a.Terms.RenewalPrice == b.Terms.RenewalPrice &&
		a.Terms.Configuration == b.Terms.Configuration &&
		a.Terms.Conditions == b.Terms.Conditions &&
		a.Terms.PurchaseURL == b.Terms.PurchaseURL &&
		a.Availability == b.Availability &&
		fmt.Sprint(a.ExpiresAt) == fmt.Sprint(b.ExpiresAt)
}

func (s *Store) ListOffers(ctx context.Context, filter request.ListDealsRequest, now time.Time) ([]model.Offer, int64, error) {
	query := s.db.WithContext(ctx).Model(&model.Offer{}).
		Where("(expires_at IS NULL OR expires_at > ?) AND availability NOT IN ?", now.UTC(), []string{"sold_out", "expired"})
	if filter.Keyword != "" {
		pattern := containsPattern(filter.Keyword)
		query = query.Where(`(merchant LIKE ? ESCAPE '\' OR plan LIKE ? ESCAPE '\' OR configuration LIKE ? ESCAPE '\')`,
			pattern, pattern, pattern)
	}
	if filter.Region != "" {
		query = query.Where(`region LIKE ? ESCAPE '\'`, containsPattern(filter.Region))
	}
	if filter.BillingMonths != nil {
		query = query.Where("billing_months = ?", *filter.BillingMonths)
	}
	if filter.Source != "" {
		ids := s.db.Model(&model.SourceEvidence{}).Select("deal_id").Where("kind = ?", filter.Source)
		query = query.Where("id IN (?)", ids)
	}
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var records []model.Offer
	if err := query.Order("changed_at DESC, id DESC").Offset((filter.Page - 1) * filter.PageSize).
		Limit(filter.PageSize).Find(&records).Error; err != nil {
		return nil, 0, err
	}
	return records, total, nil
}

func (s *Store) ListEvidence(ctx context.Context, ids []uint) ([]model.SourceEvidence, error) {
	var evidence []model.SourceEvidence
	err := s.db.WithContext(ctx).Where("deal_id IN ?", ids).Order("seen_at DESC").Find(&evidence).Error
	return evidence, err
}

func containsPattern(value string) string {
	escape := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return "%" + escape.Replace(value) + "%"
}
