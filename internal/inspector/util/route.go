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
		if seen[route.ISP] || len(route.Hops) > 64 || !probe.HasValidRouteHop(route.Hops) {
			return &common.InvalidParamError{Message: fmt.Sprintf("invalid route for isp %s", route.ISP)}
		}
		seen[route.ISP] = true
	}
	return nil
}
