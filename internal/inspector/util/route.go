package util

import (
	"VPSBenchmarkBackend/internal/common"
	"VPSBenchmarkBackend/internal/inspector/model"
	"VPSBenchmarkBackend/internal/inspector/probe"
	"VPSBenchmarkBackend/internal/inspector/request"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"
)

// RoutePutInterval 同一主机两次路由上报之间的最小间隔
const RoutePutInterval = 30 * time.Second

// RouteHash 精确指纹包含成功响应的 TTL，避免目标跳数变化被快速匹配掩盖。
func RouteHash(hops []model.RouteHop) string {
	var sb strings.Builder
	for _, hop := range hops {
		if hop.IP == "" {
			continue
		}
		fmt.Fprintf(&sb, "%d|%s|%s\n", hop.Hop, hop.IP, hop.ASN)
	}
	sum := sha256.Sum256([]byte(sb.String()))
	return hex.EncodeToString(sum[:])
}

// RouteTargetTTL 只有跳数严格递增、最后一跳到达指定目标的探测才参与容错比较。
func RouteTargetTTL(target string, hops []model.RouteHop) int {
	if target == "" {
		return 0
	}
	ttl, last := 0, model.RouteHop{}
	for _, h := range hops {
		if h.Hop <= ttl {
			return 0
		}
		ttl = h.Hop
		if h.IP != "" {
			last = h
		}
	}
	if last.IP != target {
		return 0
	}
	return last.Hop
}

// SameRoute 比较同目标、同到达 TTL 的有序路径。超时或缺失的跳不提供证据；
// 允许同 ASN 同地区的孤立 IP 轮换，但两侧必须都有共同响应且 IP 一致的锚点。
func SameRoute(target string, a, b []model.RouteHop) bool {
	ttl := RouteTargetTTL(target, a)
	if ttl == 0 || ttl != RouteTargetTTL(target, b) {
		return false
	}
	anchor, rotation := false, false
	for i, j := 0, 0; i < len(a) && j < len(b); {
		x, y := a[i], b[j]
		if x.Hop >= ttl || y.Hop >= ttl {
			break // 目标可作为轮换节点的后锚点，但不能是唯一共同节点。
		}
		if x.Hop < y.Hop {
			i++
			continue
		}
		if x.Hop > y.Hop {
			j++
			continue
		}
		i++
		j++
		if x.IP == "" || y.IP == "" {
			continue
		}
		if x.IP == y.IP {
			anchor, rotation = true, false
			continue
		}
		if !anchor || rotation || x.ASN == "" || x.ASN != y.ASN || x.Geo == "" || x.Geo != y.Geo {
			return false
		}
		rotation = true
	}
	return anchor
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
		if seen[route.ISP] || len(route.Hops) > 64 || !probe.HasValidRouteHop(route.Hops) {
			return &common.InvalidParamError{Message: fmt.Sprintf("invalid route for isp %s", route.ISP)}
		}
		seen[route.ISP] = true
	}
	return nil
}
