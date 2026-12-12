package request

type ListDealsRequest struct {
	Keyword       string `form:"q" binding:"max=120"`
	Region        string `form:"region" binding:"max=120"`
	BillingMonths *int   `form:"billing_months" binding:"omitempty,gte=0,lte=120"`
	Source        string `form:"source" binding:"omitempty,oneof=website telegram merchant_forum community email manual"`
	Page          int    `form:"page" binding:"gte=1,lte=100000"`
	PageSize      int    `form:"page_size" binding:"gte=1,lte=50"`
}
