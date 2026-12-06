package test

import (
	"VPSBenchmarkBackend/internal/inspector/model"
	"VPSBenchmarkBackend/internal/inspector/request"
	"VPSBenchmarkBackend/internal/inspector/util"
	"testing"
	"time"
)

func TestReturnPingValidation(t *testing.T) {
	now := time.Date(2026, 12, 3, 6, 0, 0, 0, time.UTC)
	valid := request.ReturnPingSample{
		ISP: model.ISPTelecom, Target: "::ffff:219.141.136.12", Sent: 3,
	}
	for _, tt := range []struct {
		name    string
		change  func(*request.PutReturnPingRequest)
		wantErr bool
	}{
		{name: "all packets lost is a valid sample"},
		{name: "partial loss", change: func(req *request.PutReturnPingRequest) {
			req.Samples[0].Received = 1
			req.Samples[0].RTT = 160.5
		}},
		{name: "RTT without an answer", wantErr: true, change: func(req *request.PutReturnPingRequest) {
			req.Samples[0].RTT = 160.5
		}},
		{name: "no packets sent", wantErr: true, change: func(req *request.PutReturnPingRequest) {
			req.Samples[0].Sent = 0
		}},
		{name: "more answers than packets", wantErr: true, change: func(req *request.PutReturnPingRequest) {
			req.Samples[0].Received = 4
		}},
		{name: "duplicate ISP", wantErr: true, change: func(req *request.PutReturnPingRequest) {
			req.Samples = append(req.Samples, valid)
		}},
		{name: "stale timestamp", wantErr: true, change: func(req *request.PutReturnPingRequest) {
			req.Time = now.Add(-2 * time.Hour)
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req := request.PutReturnPingRequest{HostID: 1, Time: now, Samples: []request.ReturnPingSample{valid}}
			if tt.change != nil {
				tt.change(&req)
			}
			if err := util.ValidateReturnPing(&req, now); (err != nil) != tt.wantErr {
				t.Fatalf("ValidateReturnPing error = %v, want error: %t", err, tt.wantErr)
			}
			if !tt.wantErr && req.Samples[0].Target != "219.141.136.12" {
				t.Errorf("target was not normalized: %q", req.Samples[0].Target)
			}
		})
	}
}
