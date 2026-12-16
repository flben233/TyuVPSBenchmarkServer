package model

import "time"

// 三网回程路由探测的ISP标识
const (
	ISPTelecom = "telecom"
	ISPUnicom  = "unicom"
	ISPMobile  = "mobile"
)

// RouteHop 回程路由单跳信息，由agent从nexttrace --raw的管道分隔输出解析得到
type RouteHop struct {
	Hop      int     `json:"hop"`      // 跳数（TTL，从1开始）
	IP       string  `json:"ip"`       // 节点IP，超时跳为空
	Hostname string  `json:"hostname"` // 主机名，可能为空
	RTT      string  `json:"rtt_ms"`   // 原始rtt_ms字段文本，超时跳为空
	ASN      string  `json:"asn"`      // AS号，可能为空
	Geo      string  `json:"geo"`      // 国家/省份/城市/区县/归属地组合文本
	Latency  float64 `json:"latency"`  // 解析出的往返时延（ms），超时或无法解析时为0
}

// InspectRouteRecord 探针主机回程路由记录，同一主机同一ISP仅保存去重后的路由
type InspectRouteRecord struct {
	ID        int64     `gorm:"primaryKey" json:"id"`
	HostID    int64     `gorm:"uniqueIndex:idx_route_host_isp_hash" json:"host_id"`
	ISP       string    `gorm:"uniqueIndex:idx_route_host_isp_hash;size:16" json:"isp"` // telecom|unicom|mobile
	Target    string    `gorm:"size:45" json:"target"`
	TargetTTL int       `json:"-"` // 到达目标的跳数；0 仅精确匹配，NULL 为待归并的旧记录
	RouteHash string    `gorm:"uniqueIndex:idx_route_host_isp_hash;size:64" json:"route_hash"`
	Hops      string    `gorm:"type:text" json:"hops"` // RouteHop数组的JSON
	FirstTime time.Time `json:"first_time"`
	LastTime  time.Time `json:"last_time"`
}
