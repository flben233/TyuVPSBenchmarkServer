package request

type AddReportRequest struct {
	HTML      string `json:"html" binding:"required"`
	MonitorID *int64 `json:"monitor_id"`
	OtherInfo string `json:"other_info"`
}

type DeleteReportRequest struct {
	ID string `json:"id" binding:"required"`
}

type UpdateReportRequest struct {
	MerchantID *string `json:"merchant_id" binding:"omitempty,max=255"` // 省略保留原值，空串恢复自动关联
	ID         string  `json:"id" binding:"required"`
	MonitorID  *int64  `json:"monitor_id"`
	OtherInfo  string  `json:"other_info"`
}
