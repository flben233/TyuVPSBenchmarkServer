package util

import (
	"VPSBenchmarkBackend/internal/common"
	"VPSBenchmarkBackend/internal/inspector/model"
	"VPSBenchmarkBackend/internal/inspector/request"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	// RoutePutInterval 同一主机两次路由上报之间的最小间隔
	RoutePutInterval = 30 * time.Second

	// DefaultAgentRouteInterval Agent回程路由探测间隔默认值
	DefaultAgentRouteInterval = 24 * time.Hour
)

// ParseRouteOutput 解析nexttrace --raw的管道分隔输出（ttl|ip|hostname|rtt_ms|asn|country|prov|city|district|owner|lat|lng，
// 超时跳为 ttl|*||||||），返回按跳数升序归一化后的路由跳列表。
// 同一跳会因多次探测输出多行，仅保留首个成功探测的结果，全部探测都超时的跳保留为超时跳（IP为空）；
// 空行、提示行与无法解析的行会被忽略。
func ParseRouteOutput(output string) []model.RouteHop {
	type hopState struct {
		success bool
		hop     model.RouteHop
	}
	states := make(map[int]hopState)
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Split(line, "|")
		ttl, err := strconv.Atoi(strings.TrimSpace(fields[0]))
		if err != nil {
			continue
		}
		state, seen := states[ttl]
		if state.success {
			continue
		}
		if len(fields) < 2 {
			continue
		}
		// 超时跳：IP为*或空，此时后续字段缺失或为空，先占位，若同TTL后续探测成功则覆盖
		if fields[1] == "" || fields[1] == "*" {
			if !seen {
				states[ttl] = hopState{}
			}
			continue
		}
		// 字段数不足的正常格式行视为异常输出，忽略
		if len(fields) < 10 {
			continue
		}
		latency, err := strconv.ParseFloat(strings.TrimSpace(fields[3]), 64)
		if err != nil {
			latency = 0
		}
		states[ttl] = hopState{
			success: true,
			hop: model.RouteHop{
				Hop:      ttl,
				IP:       strings.TrimSpace(fields[1]),
				Hostname: strings.TrimSpace(fields[2]),
				RTT:      strings.TrimSpace(fields[3]),
				ASN:      strings.TrimSpace(fields[4]),
				Geo:      combineGeo(fields[5], fields[6], fields[7], fields[8], fields[9]),
				Latency:  latency,
			},
		}
	}
	// 每个TTL取首个成功探测结果；没有成功探测但出现过的TTL保留为超时跳
	ttls := make([]int, 0, len(states))
	for ttl := range states {
		ttls = append(ttls, ttl)
	}
	// 按TTL升序排序
	sort.Ints(ttls)
	hops := make([]model.RouteHop, 0, len(ttls))
	for _, ttl := range ttls {
		if states[ttl].success {
			hops = append(hops, states[ttl].hop)
		} else {
			hops = append(hops, model.RouteHop{Hop: ttl})
		}
	}
	return hops
}

// combineGeo 将国家/省份/城市/区县/归属地合并为一段展示文本
func combineGeo(parts ...string) string {
	nonEmpty := make([]string, 0, len(parts))
	for _, part := range parts {
		if part = strings.TrimSpace(part); part != "" {
			nonEmpty = append(nonEmpty, part)
		}
	}
	return strings.Join(nonEmpty, " ")
}

// RouteHash 计算路由指纹：对每一跳的 ip|asn 按顺序做稳定序列化后取SHA-256，
// 时延等易变字段不参与计算，同一节点的RTT抖动不会导致哈希变化；
// 超时跳（IP为空）是探测的瞬时结果，同样不参与计算，避免其抖动被误判为路由变更
func RouteHash(hops []model.RouteHop) string {
	var sb strings.Builder
	for _, hop := range hops {
		if hop.IP == "" {
			continue
		}
		sb.WriteString(hop.IP)
		sb.WriteString("|")
		sb.WriteString(hop.ASN)
		sb.WriteString("\n")
	}
	sum := sha256.Sum256([]byte(sb.String()))
	return hex.EncodeToString(sum[:])
}

// ValidateRouteItems 校验agent上报的路由条目形状：ISP必须属于三网白名单，且跳列表非空。
// 纯内存校验不触库，任一条目非法即返回 *common.InvalidParamError
func ValidateRouteItems(routes []request.RouteReportItem) error {
	if len(routes) == 0 || len(routes) > 3 {
		return &common.InvalidParamError{Message: "invalid route count"}
	}
	seen := make(map[string]bool, len(routes))
	for _, route := range routes {
		switch route.ISP {
		case model.ISPTelecom, model.ISPUnicom, model.ISPMobile:
		default:
			return &common.InvalidParamError{Message: fmt.Sprintf("invalid isp: %s", route.ISP)}
		}
		if len(route.Hops) == 0 {
			return &common.InvalidParamError{Message: fmt.Sprintf("route for isp %s has no hops", route.ISP)}
		}
		if seen[route.ISP] || len(route.Hops) > 64 || !HasValidRouteHop(route.Hops) {
			return &common.InvalidParamError{Message: fmt.Sprintf("invalid route for isp %s", route.ISP)}
		}
		seen[route.ISP] = true
	}
	return nil
}

// AgentRouteInterval 读取Agent路由探测间隔，未设置或非法（含零值、负值）时回退默认24小时
func AgentRouteInterval() time.Duration {
	raw := os.Getenv("INSPECTOR_ROUTE_INTERVAL")
	if raw == "" {
		return DefaultAgentRouteInterval
	}
	interval, err := time.ParseDuration(raw)
	if err != nil || interval <= 0 {
		log.Printf("Invalid INSPECTOR_ROUTE_INTERVAL %q, fallback to default", raw)
		return DefaultAgentRouteInterval
	}
	return interval
}

// EnvWithDefault 读取环境变量，未设置或为空时返回回退值
func EnvWithDefault(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

// HasValidRouteHop 判断解析结果中是否存在至少一个有效节点（IP非空）
func HasValidRouteHop(hops []model.RouteHop) bool {
	for _, hop := range hops {
		if hop.IP != "" {
			return true
		}
	}
	return false
}
