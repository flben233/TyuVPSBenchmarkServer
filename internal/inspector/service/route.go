package service

import (
	"VPSBenchmarkBackend/internal/common"
	"VPSBenchmarkBackend/internal/inspector/model"
	"VPSBenchmarkBackend/internal/inspector/request"
	"VPSBenchmarkBackend/internal/inspector/response"
	"VPSBenchmarkBackend/internal/inspector/store"
	"VPSBenchmarkBackend/internal/inspector/util"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log"
	"net/netip"
	"time"
)

var routeReports reportLimiter

// PutRouteData 保存agent上报的回程路由数据，按主机限流，服务端基于跳列表计算路由哈希
func PutRouteData(hostID int64, routes []request.RouteReportItem) error {
	// 先校验请求形状，纯内存校验不触库
	if err := util.ValidateRouteItems(routes); err != nil {
		return err
	}
	// 校验主机存在
	if _, err := store.GetHostByID(hostID); err != nil {
		return &common.InvalidParamError{Message: fmt.Sprintf("host %d not found", hostID)}
	}

	now := time.Now()
	records := make([]model.InspectRouteRecord, 0, len(routes))
	for _, route := range routes {
		hash := util.RouteHash(route.Hops)
		target := route.Target
		if target != "" {
			address, err := netip.ParseAddr(target)
			if err != nil || address.Zone() != "" {
				return &common.InvalidParamError{Message: "invalid route target"}
			}
			target = address.Unmap().String()
			hash = fmt.Sprintf("%x", sha256.Sum256([]byte(target+"|"+hash)))
		}
		hopsJSON, err := json.Marshal(route.Hops)
		if err != nil {
			return fmt.Errorf("failed to marshal route hops for host %d: %w", hostID, err)
		}
		records = append(records, model.InspectRouteRecord{
			HostID: hostID, ISP: route.ISP, Target: target, RouteHash: hash,
			Hops: string(hopsJSON), FirstTime: now, LastTime: now,
		})
	}
	return routeReports.run(hostID, util.RoutePutInterval, func() error {
		return store.SaveRouteRecords(records)
	})
}

// GetHostRoutes 查询主机回程路由记录，校验主机属于当前用户
func GetHostRoutes(userID, hostID int64) ([]response.RouteRecordData, error) {
	if !hostOwnedByUser(userID, hostID) {
		return nil, &common.InvalidParamError{Message: fmt.Sprintf("host %d not found or not owned by user", hostID)}
	}
	return buildRouteRecords(hostID)
}

// buildRouteRecords 查询并组装主机的回程路由记录
func buildRouteRecords(hostID int64) ([]response.RouteRecordData, error) {
	records, err := store.ListRouteRecordsByHost(hostID)
	if err != nil {
		return nil, err
	}
	data := make([]response.RouteRecordData, 0, len(records))
	for _, record := range records {
		var hops []model.RouteHop
		if err := json.Unmarshal([]byte(record.Hops), &hops); err != nil {
			log.Printf("Failed to unmarshal route hops for record %d: %v", record.ID, err)
			hops = []model.RouteHop{}
		}
		data = append(data, response.RouteRecordData{
			ISP:       record.ISP,
			Target:    record.Target,
			RouteHash: record.RouteHash,
			Hops:      hops,
			FirstTime: record.FirstTime,
			LastTime:  record.LastTime,
		})
	}
	return data, nil
}
