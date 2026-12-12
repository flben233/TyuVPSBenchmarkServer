package response

import (
	"time"

	"VPSBenchmarkBackend/internal/deals/model"
)

type Deal struct {
	model.OfferTerms
	ID           uint                   `json:"id"`
	Merchant     string                 `json:"merchant"`
	ExpiresAt    *time.Time             `json:"expires_at,omitempty"`
	VerifiedAt   *time.Time             `json:"verified_at,omitempty"`
	Verification string                 `json:"verification"`
	UpdatedAt    time.Time              `json:"updated_at"`
	Affiliate    bool                   `json:"affiliate"`
	Sources      []model.SourceEvidence `json:"sources"`
	Title        string                 `json:"title"`
	Method       string                 `json:"method,omitempty"`
	FirstSeen    time.Time              `json:"first_seen"`
	Options      []Option               `json:"options"`
}

type Option struct {
	model.OfferTerms
	ID           uint               `json:"id"`
	Availability string             `json:"availability"`
	Affiliate    bool               `json:"affiliate"`
	History      []model.PricePoint `json:"history,omitempty"`
}
