package response

import (
	reports "VPSBenchmarkBackend/internal/report/model"
	"time"
)

type MerchantPage struct {
	Merchant *reports.Merchant    `json:"merchant"`
	Reports  []reports.ReportLink `json:"reports"`
	Deals    []Deal               `json:"deals"`
	Total    int64                `json:"total"`
}

type PageLink struct {
	Loc     string     `json:"loc"`
	LastMod *time.Time `json:"lastmod,omitempty"`
}
