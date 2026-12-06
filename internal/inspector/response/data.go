package response

import (
	"VPSBenchmarkBackend/internal/inspector/model"
	"VPSBenchmarkBackend/pkg/perfmon"
	"time"
)

type HostData struct {
	Sent                 float64           `json:"sent"`
	Recv                 float64           `json:"recv"`
	Ping                 []PingPointData   `json:"ping"`
	Status               []StatusPointData `json:"status"`
	ReturnPing           []ReturnPingPoint `json:"return_ping"`
	Loss                 float64           `json:"loss"`
	LatestPing           float32           `json:"latest_ping"`
	ID                   string            `json:"id"`
	Target               string            `json:"target"`
	MonitorType          string            `json:"monitor_type"`
	Name                 string            `json:"name"`
	Tags                 string            `json:"tags"` // json array of strings
	Notify               bool              `json:"notify"`
	NotifyTolerance      int64             `json:"notify_tolerance"`
	TrafficSettlementDay int               `json:"traffic_settlement_day"`
	MonthlyTrafficLimit  float64           `json:"monthly_traffic_limit"`
	CustomOrder          int               `json:"custom_order"`
	TrafficUsage         float64           `json:"traffic_usage"`
	LastUpdate           time.Time         `json:"last_update"`
	perfmon.ServerStatus
}

type HostListResponse struct {
	ID                   string    `json:"id"`
	UserID               int64     `json:"user_id"`
	Target               string    `json:"target"`
	MonitorType          string    `json:"monitor_type"`
	Name                 string    `json:"name"`
	Tags                 string    `json:"tags"` // json array of strings
	Notify               bool      `json:"notify"`
	NotifyTolerance      int64     `json:"notify_tolerance"`
	TrafficSettlementDay int       `json:"traffic_settlement_day"`
	MonthlyTrafficLimit  float64   `json:"monthly_traffic_limit"`
	CustomOrder          int       `json:"custom_order"`
	LastUpdate           time.Time `json:"last_update"`
	perfmon.ServerStatus
}

type SettingData struct {
	NotifyURL      *string  `json:"notify_url"`
	BgURL          *string  `json:"bg_url"`
	VisitorEnabled bool     `json:"visitor_enabled"`
	AllowedHostIDs []string `json:"allowed_host_ids"`
}

type VisitorHostData struct {
	Sent        float64           `json:"sent"`
	Recv        float64           `json:"recv"`
	Ping        []PingPointData   `json:"ping"`
	Status      []StatusPointData `json:"status"`
	ReturnPing  []ReturnPingPoint `json:"return_ping"`
	Loss        float64           `json:"loss"`
	LatestPing  float32           `json:"latest_ping"`
	MonitorType string            `json:"monitor_type"`
	Name        string            `json:"name"`
	Tags        string            `json:"tags"`
	LastUpdate  time.Time         `json:"last_update"`
	perfmon.ServerStatus
}

type VisitorPageData struct {
	OwnerName string            `json:"owner_name"`
	OwnerID   string            `json:"owner_id"`
	BgURL     *string           `json:"bg_url"`
	Hosts     []VisitorHostData `json:"hosts"`
}

type PingPointData struct {
	Latency float32   `json:"latency"` // 单位ms，为0表示丢包
	Time    time.Time `json:"time"`    // 纳秒
}

type StatusPointData struct {
	Cpu      float64   `json:"cpu"`      // 单位%
	Mem      float64   `json:"mem"`      // 单位%
	Upload   float64   `json:"upload"`   // 单位Mbps
	Download float64   `json:"download"` // 单位Mbps
	Time     time.Time `json:"time"`     // 纳秒
}

type ReturnPingPoint struct {
	ISP      string    `json:"isp"`
	Target   string    `json:"target"`
	Time     time.Time `json:"time"`
	RTT      *float64  `json:"rtt_ms"` // null when no probe packets answered
	Sent     int64     `json:"sent"`
	Received int64     `json:"received"`
}

// RouteRecordData 主机回程路由记录，Hops为按跳数升序的归一化跳列表
type RouteRecordData struct {
	ISP       string           `json:"isp"` // telecom|unicom|mobile
	Target    string           `json:"target,omitempty"`
	RouteHash string           `json:"route_hash"`
	Hops      []model.RouteHop `json:"hops"`
	FirstTime time.Time        `json:"first_time"`
	LastTime  time.Time        `json:"last_time"`
}
