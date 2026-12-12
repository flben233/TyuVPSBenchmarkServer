package request

type Manage struct {
	Action     string `json:"action" binding:"required,oneof=remove restore check edit create promote register vendor source collect"`
	ID         uint   `json:"id"`
	Key        string `json:"key" binding:"max=160"`
	Title      string `json:"title" binding:"max=160"`
	Host       string `json:"host" binding:"max=255"`
	Merchant   string `json:"merchant" binding:"max=160"`
	Conditions string `json:"conditions" binding:"max=400"`
	Coupon     string `json:"coupon" binding:"max=80"`
	URL        string `json:"url" binding:"max=4096"`
	Disabled   bool   `json:"disabled"`
}
