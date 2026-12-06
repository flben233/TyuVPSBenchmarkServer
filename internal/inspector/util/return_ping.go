package util

import (
	"VPSBenchmarkBackend/internal/common"
	"VPSBenchmarkBackend/internal/inspector/model"
	"VPSBenchmarkBackend/internal/inspector/request"
	"math"
	"net/netip"
	"time"
)

func ValidateReturnPing(req *request.PutReturnPingRequest, now time.Time) error {
	if req.HostID <= 0 || len(req.Samples) < 1 || len(req.Samples) > 3 {
		return &common.InvalidParamError{Message: "invalid host ID or sample count"}
	}
	if req.Time.Before(now.Add(-time.Hour)) || req.Time.After(now.Add(time.Minute)) {
		return &common.InvalidParamError{Message: "invalid probe timestamp"}
	}

	seen := make(map[string]bool, len(req.Samples))
	for i, sample := range req.Samples {
		switch sample.ISP {
		case model.ISPTelecom, model.ISPUnicom, model.ISPMobile:
		default:
			return &common.InvalidParamError{Message: "invalid ISP"}
		}
		target, err := netip.ParseAddr(sample.Target)
		if err != nil || target.Zone() != "" || seen[sample.ISP] {
			return &common.InvalidParamError{Message: "invalid target or duplicate ISP"}
		}
		if sample.Sent < 1 || sample.Sent > 3 || sample.Received < 0 || sample.Received > sample.Sent {
			return &common.InvalidParamError{Message: "invalid packet counts"}
		}
		if math.IsNaN(sample.RTT) || sample.RTT < 0 || sample.RTT > 10000 || (sample.Received == 0 && sample.RTT != 0) {
			return &common.InvalidParamError{Message: "invalid RTT"}
		}
		req.Samples[i].Target = target.Unmap().String()
		seen[sample.ISP] = true
	}
	return nil
}
