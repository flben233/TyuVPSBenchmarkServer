package service

import (
	authStore "VPSBenchmarkBackend/internal/auth/store"
	"VPSBenchmarkBackend/internal/common"
	"VPSBenchmarkBackend/internal/inspector/response"
	"VPSBenchmarkBackend/internal/inspector/store"
	"VPSBenchmarkBackend/internal/inspector/util"
	"errors"
	"fmt"
	"log"
	"strconv"

	"gorm.io/gorm"
)

func GetVisitorPage(ownerID, start, end int64, interval string) (*response.VisitorPageData, error) {
	setting, err := store.GetSettingByUserID(ownerID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, &common.InvalidParamError{Message: "visitor page is not set up"}
		}
		return nil, fmt.Errorf("failed to get user settings: %w", err)
	}
	if !setting.VisitorEnabled {
		return nil, &common.InvalidParamError{Message: "visitor page is disabled"}
	}

	allowedHostIDs, err := parseAllowedHostIDs(setting.AllowedHostIDs)
	if err != nil {
		return nil, fmt.Errorf("failed to parse allowed host ids: %w", err)
	}

	allowedHostSet := make(map[int64]struct{}, len(allowedHostIDs))
	for _, hostID := range allowedHostIDs {
		id, err := strconv.ParseInt(hostID, 10, 64)
		if err != nil {
			return nil, err
		}
		allowedHostSet[id] = struct{}{}
	}

	hosts, err := store.ListHostsByUser(ownerID)
	if err != nil {
		return nil, err
	}

	// 按 custom_order 和名称排序
	util.SortHosts(hosts)

	visitorHosts := make([]response.VisitorHostData, 0, len(allowedHostSet))
	for _, host := range hosts {
		if _, ok := allowedHostSet[host.ID]; !ok {
			continue
		}
		pingPoints, statusPoints, err := buildHostSeries(host.ID, start, end, interval)
		if err != nil {
			return nil, err
		}

		recv, sent, err := store.QueryTrafficSum(host.ID, start, end)
		if err != nil {
			return nil, err
		}
		latestPing, err := store.QueryLatestPing(host.ID, start, end)
		if err != nil {
			return nil, err
		}
		lossRate, err := store.QueryLossRate(host.ID, start, end)
		if err != nil {
			return nil, err
		}
		returnPing, err := queryVisitorReturnPing(host.ID, start, end, interval)
		if err != nil {
			return nil, err
		}

		visitorHosts = append(visitorHosts, response.VisitorHostData{
			Ping:         pingPoints,
			Status:       statusPoints,
			Loss:         lossRate,
			Sent:         sent,
			Recv:         recv,
			MonitorType:  host.MonitorType,
			Name:         host.Name,
			Tags:         host.Tags,
			LatestPing:   latestPing,
			LastUpdate:   host.LastUpdate,
			ReturnPing:   returnPing,
			ServerStatus: host.ServerStatus,
		})
	}

	user, err := authStore.GetUserByID(ownerID)
	if err != nil {
		log.Printf("failed to get user by id %d: %v", ownerID, err)
		return nil, fmt.Errorf("failed to get user info")
	}

	return &response.VisitorPageData{
		OwnerID:   strconv.FormatInt(ownerID, 10),
		OwnerName: user.Name,
		BgURL:     setting.BgURL,
		Hosts:     visitorHosts,
	}, nil
}
