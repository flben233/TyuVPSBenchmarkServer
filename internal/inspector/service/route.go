package service

import (
	"VPSBenchmarkBackend/internal/common"
	"VPSBenchmarkBackend/internal/inspector/model"
	"VPSBenchmarkBackend/internal/inspector/request"
	"VPSBenchmarkBackend/internal/inspector/response"
	"VPSBenchmarkBackend/internal/inspector/store"
	"VPSBenchmarkBackend/internal/inspector/util"
	"encoding/json"
	"fmt"
	"log"
	"net/netip"
)

var routeReports reportLimiter

// PutRouteData 校验并归一化上报目标，按主机限流。
func PutRouteData(hostID int64, routes []request.RouteReportItem) error {
	// 先校验请求形状，纯内存校验不触库
	if err := util.ValidateRouteItems(routes); err != nil {
		return err
	}
	// 校验主机存在
	if _, err := store.GetHostByID(hostID); err != nil {
		return &common.InvalidParamError{Message: fmt.Sprintf("host %d not found", hostID)}
	}

	for i, route := range routes {
		if target := route.Target; target != "" {
			address, err := netip.ParseAddr(target)
			if err != nil || address.Zone() != "" {
				return &common.InvalidParamError{Message: "invalid route target"}
			}
			routes[i].Target = address.Unmap().String()
		}
	}
	return routeReports.run(hostID, util.RoutePutInterval, func() error {
		return store.SaveRouteRecords(hostID, routes)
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
