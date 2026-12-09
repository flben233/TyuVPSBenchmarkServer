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
}
