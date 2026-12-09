package service

import (
	"context"
	"errors"
	"time"

	"VPSBenchmarkBackend/internal/deals/model"
	"VPSBenchmarkBackend/internal/deals/request"
	"VPSBenchmarkBackend/internal/deals/response"
)

var ErrStoreUnavailable = errors.New("deals store unavailable")

func ListDeals(ctx context.Context, filter request.ListDealsRequest) ([]response.Deal, int64, error) {
	if scheduled == nil {
		return nil, 0, ErrStoreUnavailable
	}
	return scheduled.List(ctx, filter, time.Now())
}

func (p *Pipeline) List(ctx context.Context, filter request.ListDealsRequest, now time.Time) ([]response.Deal, int64, error) {
	records, total, err := p.store.ListOffers(ctx, filter, now)
	if err != nil {
		return nil, 0, err
	}
	results := make([]response.Deal, 0, len(records))
	if len(records) == 0 {
		return results, total, nil
	}

	ids := make([]uint, 0, len(records))
	for _, record := range records {
		ids = append(ids, record.ID)
	}
	evidence, err := p.store.ListEvidence(ctx, ids)
	if err != nil {
		return nil, 0, err
	}
	byOffer := make(map[uint][]model.SourceEvidence, len(records))
	for _, source := range evidence {
		byOffer[source.DealID] = append(byOffer[source.DealID], source)
	}
	for _, record := range records {
		link, affiliate := p.merchantByID[record.MerchantID].PurchaseLink(record.Terms.PurchaseURL)
		record.Terms.PurchaseURL = link
		status := "unverified"
		if record.VerifiedAt != nil {
			status = "verified"
			if now.Sub(*record.VerifiedAt) > 7*24*time.Hour {
				status = "stale"
			}
		}
		results = append(results, response.Deal{
			OfferTerms:   record.Terms,
			ID:           record.ID,
			Merchant:     record.Merchant,
			ExpiresAt:    record.ExpiresAt,
			VerifiedAt:   record.VerifiedAt,
			Verification: status,
			UpdatedAt:    record.ChangedAt,
			Affiliate:    affiliate,
			Sources:      byOffer[record.ID],
		})
	}
	return results, total, nil
}
