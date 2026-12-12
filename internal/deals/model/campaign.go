package model

import "time"

const (
	Active        = "active"
	Hidden        = "hidden"
	Stock         = "stock"
	Ended         = "ended"
	Stopped       = "stopped"
	Removed       = "removed"
	TrackingLimit = 30 * 24 * time.Hour
)

type Campaign struct {
	ID         uint
	Key        string `gorm:"uniqueIndex" json:"-"`
	MerchantID string `gorm:"index"`
	Merchant   string
	Title      string
	State      string `gorm:"index"`
	Reason     string
	FirstSeen  time.Time
	Changed    time.Time `gorm:"index"`
	Confirmed  time.Time
	Checked    *time.Time
	Verified   *time.Time
	Method     string
	NextCheck  time.Time `gorm:"index"`
	ExpiresAt  *time.Time
	Revision   uint
	TrackStock bool
}

func (Campaign) TableName() string { return "deals_campaigns" }
func (c Campaign) Terminal() bool {
	return c.State == Ended || c.State == Stopped || c.State == Removed
}

type PricePoint struct {
	ID         uint      `json:"-"`
	OfferID    uint      `gorm:"index" json:"-"`
	CampaignID uint      `json:"campaign_id"`
	Comparison string    `gorm:"index" json:"-"`
	At         time.Time `json:"at"`
	Price      string    `json:"price"`
	Renewal    string    `json:"renewal,omitempty"`
	Method     string    `json:"method"`
	Source     string    `json:"source"`
}

func (PricePoint) TableName() string { return "deals_prices" }

type Vendor struct {
	ID       string `gorm:"primaryKey"`
	Name     string
	Host     string `gorm:"uniqueIndex"`
	Manual   bool
	Disabled bool
}

func (Vendor) TableName() string { return "deals_vendors" }

type Audit struct {
	ID        uint
	Actor     int64
	Action    string
	Target    string
	Detail    string
	CreatedAt time.Time
}

func (Audit) TableName() string { return "deals_admin_log" }

type Schedule struct {
	ID     string `gorm:"primaryKey"`
	Cutoff time.Time
	Tokens int64
}

func (Schedule) TableName() string { return "deals_schedule" }
