package model

import "time"

// Merchant 仅用于公开页面，域名为商家注册时确定的唯一地址。
type Merchant struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Host        string `json:"host"`
	ReportCount int    `json:"report_count"`
}

type ReportLink struct {
	ReportID   string    `json:"id"`
	Title      string    `json:"title"`
	Time       time.Time `json:"time"`
	UpdatedAt  time.Time `json:"updated_at"`
	MerchantID string    `json:"merchant_id,omitempty"`
}
