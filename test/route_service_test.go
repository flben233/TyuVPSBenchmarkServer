package test

import (
	"VPSBenchmarkBackend/internal/common"
	"VPSBenchmarkBackend/internal/inspector/model"
	"VPSBenchmarkBackend/internal/inspector/request"
	"VPSBenchmarkBackend/internal/inspector/util"
	"errors"
	"testing"
)

func TestRouteValidateItems(t *testing.T) {
	tests := []struct {
		name   string
		routes []request.RouteReportItem
	}{
		{
			name: "invalid isp reports shape error",
			routes: []request.RouteReportItem{
				{ISP: "bogus", Hops: []model.RouteHop{{Hop: 1, IP: "1.1.1.1"}}},
			},
		},
		{
			name: "empty hops reports shape error",
			routes: []request.RouteReportItem{
				{ISP: model.ISPTelecom, Hops: nil},
			},
		},
		{
			name: "invalid item after valid one still reports shape error",
			routes: []request.RouteReportItem{
				{ISP: model.ISPTelecom, Hops: []model.RouteHop{{Hop: 1, IP: "1.1.1.1"}}},
				{ISP: model.ISPUnicom, Hops: []model.RouteHop{}},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := util.ValidateRouteItems(tt.routes)
			var invalidParamErr *common.InvalidParamError
			if !errors.As(err, &invalidParamErr) {
				t.Fatalf("ValidateRouteItems() error = %v, want *common.InvalidParamError", err)
			}
		})
	}

	t.Run("valid multi-isp routes pass", func(t *testing.T) {
		routes := []request.RouteReportItem{
			{ISP: model.ISPTelecom, Hops: []model.RouteHop{{Hop: 1, IP: "1.1.1.1"}}},
			{ISP: model.ISPUnicom, Hops: []model.RouteHop{{Hop: 1, IP: "2.2.2.2"}}},
			{ISP: model.ISPMobile, Hops: []model.RouteHop{{Hop: 1, IP: "3.3.3.3"}}},
		}
		if err := util.ValidateRouteItems(routes); err != nil {
			t.Errorf("ValidateRouteItems() = %v, want nil", err)
		}
	})
}
