package service

import (
	"VPSBenchmarkBackend/internal/common"
	"VPSBenchmarkBackend/internal/inspector/request"
	"VPSBenchmarkBackend/internal/inspector/response"
	"VPSBenchmarkBackend/internal/inspector/store"
	"VPSBenchmarkBackend/internal/inspector/util"
	"errors"
	"strconv"
	"time"

	"gorm.io/gorm"
)

var returnPingReports reportLimiter

func PutReturnPing(req request.PutReturnPingRequest) error {
	if err := util.ValidateReturnPing(&req, time.Now()); err != nil {
		return err
	}
	if _, err := store.GetHostByID(req.HostID); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return &common.InvalidParamError{Message: "host not found"}
		}
		return err
	}
	return returnPingReports.run(req.HostID, 30*time.Second, func() error {
		return store.SaveReturnPing(req)
	})
}

func queryVisitorReturnPing(hostID, start, end int64, interval string) ([]response.ReturnPingPoint, error) {
	points, err := store.QueryReturnPing(hostID, start, end, interval)
	// Keep target changes visible without sharing configured probe addresses.
	targets := make(map[[2]string]string)
	for i, point := range points {
		key := [2]string{point.ISP, point.Target}
		if _, exists := targets[key]; !exists {
			targets[key] = strconv.Itoa(len(targets) + 1)
		}
		points[i].Target = targets[key]
	}
	return points, err
}
