package model

import "time"

type Document struct {
	URL         string     `json:"url"`
	Text        string     `json:"text"`
	Links       []string   `json:"links"`
	Official    bool       `json:"official"`
	PublishedAt *time.Time `json:"published_at,omitempty"`
}

type Candidate struct {
	Key            string `gorm:"primaryKey"`
	SourceID       string `gorm:"index"`
	ItemID         string
	Title          string
	Author         string
	PublishedAt    time.Time
	Document       Document `gorm:"serializer:json;type:text"`
	PreviewHash    string
	Hash           string
	ProcessedHash  string
	CollectedAt    time.Time `gorm:"index"`
	ArticleReadAt  time.Time
	ArticleTriedAt time.Time
	RetryAfter     time.Time
}

func (Candidate) TableName() string { return "deals_candidates" }

type SourceProgress struct {
	SourceID string `gorm:"primaryKey"`
	Cursor   string
	NextPoll time.Time
}

func (SourceProgress) TableName() string { return "deals_source_progress" }

type PublishBatch struct {
	Day    string `gorm:"primaryKey"`
	Cutoff time.Time
}

func (PublishBatch) TableName() string { return "deals_batches" }

type OfferTerms struct {
	Plan            string `json:"plan"`
	SKU             string `json:"sku,omitempty"`
	Region          string `json:"region,omitempty"`
	Configuration   string `json:"configuration,omitempty"`
	Price           string `json:"price"`
	Currency        string `json:"currency"`
	BillingMonths   *int   `json:"billing_months"`
	RenewalPrice    string `json:"renewal_price,omitempty"`
	RenewalCurrency string `json:"renewal_currency,omitempty"`
	RenewalMonths   *int   `json:"renewal_months,omitempty"`
	Coupon          string `json:"coupon,omitempty"`
	Conditions      string `json:"conditions,omitempty"`
	Eligibility     string `json:"eligibility,omitempty"`
	PurchaseURL     string `json:"purchase_url,omitempty"`
}

type Offer struct {
	ID           uint
	Key          string `gorm:"uniqueIndex"`
	PlanKey      string `gorm:"index"`
	ProductID    string
	MerchantID   string
	Merchant     string
	Terms        OfferTerms `gorm:"embedded"`
	ExpiresAt    *time.Time
	Availability string
	VerifiedAt   *time.Time
	EvidenceRank int
	OffersSeenAt time.Time
	ChangedAt    time.Time `gorm:"index"`
}

func (Offer) TableName() string { return "deals_offers" }

type SourceEvidence struct {
	DealID       uint      `gorm:"primaryKey" json:"-"`
	Key          string    `gorm:"primaryKey;index" json:"-"`
	Kind         string    `gorm:"index" json:"kind"`
	Name         string    `json:"name"`
	URL          string    `json:"url"`
	Author       string    `json:"author,omitempty"`
	Quote        string    `json:"quote,omitempty"`
	SeenAt       time.Time `json:"seen_at"`
	DocumentHash string    `json:"-"`
}

func (SourceEvidence) TableName() string { return "deals_evidence" }

type OfferWithEvidence struct {
	Record   Offer
	Evidence SourceEvidence
}

func IsInactive(availability string) bool {
	return availability == "sold_out" || availability == "expired"
}
