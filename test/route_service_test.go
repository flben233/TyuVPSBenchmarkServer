package test

import (
	"VPSBenchmarkBackend/internal/common"
	"VPSBenchmarkBackend/internal/inspector/model"
	"VPSBenchmarkBackend/internal/inspector/request"
	"VPSBenchmarkBackend/internal/inspector/store"
	"VPSBenchmarkBackend/internal/inspector/util"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSameRoute(t *testing.T) {
	a := model.RouteHop{Hop: 1, IP: "192.0.2.1"}
	b := model.RouteHop{Hop: 2, IP: "192.0.2.2", ASN: "4837", Geo: "北京"}
	c := model.RouteHop{Hop: 3, IP: "192.0.2.3", ASN: "4837", Geo: "北京"}
	d := model.RouteHop{Hop: 4, IP: "192.0.2.4"}
	x, y := b, c
	x.IP, y.IP = "192.0.2.20", "192.0.2.30"
	otherAS, otherGeo, missing := x, x, x
	otherAS.ASN, otherGeo.Geo, missing.ASN = "4134", "香港", ""
	base := []model.RouteHop{a, b, c, d}
	for _, tt := range []struct {
		name string
		hops []model.RouteHop
		same bool
	}{
		{"timeout", []model.RouteHop{a, {Hop: 2}, c, d}, true},
		{"missing TTL", []model.RouteHop{a, c, d}, true},
		{"same IP without ASN", []model.RouteHop{a, {Hop: 2, IP: b.IP}, c, d}, true},
		{"isolated rotation before target", []model.RouteHop{a, b, y, d}, true},
		{"rotation across timeout", []model.RouteHop{a, x, {Hop: 3}, d}, true},
		{"no preceding anchor", []model.RouteHop{x, c, d}, false},
		{"consecutive changes", []model.RouteHop{a, x, y, d}, false},
		{"different ASN", []model.RouteHop{a, otherAS, c, d}, false},
		{"different region", []model.RouteHop{a, otherGeo, c, d}, false},
		{"unknown ASN", []model.RouteHop{a, missing, c, d}, false},
		{"only destination", []model.RouteHop{d}, false},
		{"unreached", []model.RouteHop{a, b, c}, false},
		{"target shifted", []model.RouteHop{a, b, c, {Hop: 5, IP: d.IP}}, false},
		{"unordered", []model.RouteHop{b, a, c, d}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if util.SameRoute(d.IP, base, tt.hops) != tt.same || util.SameRoute(d.IP, tt.hops, base) != tt.same {
				t.Fatalf("want same=%v in both directions", tt.same)
			}
		})
	}
}

func TestRouteMigrationAndReports(t *testing.T) {
	t.Setenv("DEALS_ENABLED", "0")
	path := filepath.Join(t.TempDir(), "routes.db")
	if err := common.InitDB(path); err != nil {
		t.Fatal(err)
	}
	db := common.GetDB()
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sqlDB.Close() })
	a := model.RouteHop{Hop: 1, IP: "192.0.2.1"}
	b := model.RouteHop{Hop: 2, IP: "192.0.2.2"}
	d := model.RouteHop{Hop: 3, IP: "192.0.2.3"}
	sparse := []model.RouteHop{a, {Hop: 2}, d}
	full := []model.RouteHop{a, b, d}
	early := time.Now().UTC().Add(-time.Hour)
	late := early.Add(time.Minute)
	// 旧数据中较早的稀疏样本最后一次出现得更晚。
	for i, hops := range [][]model.RouteHop{sparse, full} {
		raw, err := json.Marshal(hops)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Exec(`INSERT INTO inspect_route_records
			(host_id, isp, target, route_hash, hops, first_time, last_time)
			VALUES (1, 'unicom', ?, ?, ?, ?, ?)`, d.IP, i, string(raw),
			early.Add(time.Duration(i)*time.Second), late.Add(-time.Duration(i)*time.Second)).Error; err != nil {
			t.Fatal(err)
		}
	}
	list := func(host int64, count int) []model.InspectRouteRecord {
		t.Helper()
		rows, err := store.ListRouteRecordsByHost(host)
		if err != nil || len(rows) != count {
			t.Fatalf("host %d: got %d routes, want %d, err=%v", host, len(rows), count, err)
		}
		return rows
	}
	for range 2 {
		if err := store.InitializeRouteStore(path); err != nil {
			t.Fatal(err)
		}
		r := list(1, 1)[0]
		if !r.FirstTime.Equal(early) || !r.LastTime.Equal(late) || r.TargetTTL != 3 || !strings.Contains(r.Hops, b.IP) {
			t.Fatalf("unexpected representative: %+v", r)
		}
	}
	save := func(host int64, isp, target string, hops []model.RouteHop) {
		t.Helper()
		if err := store.SaveRouteRecords(host, []request.RouteReportItem{{ISP: isp, Target: target, Hops: hops}}); err != nil {
			t.Fatal(err)
		}
	}
	save(1, "unicom", d.IP, sparse)
	save(1, "unicom", d.IP, full)
	r := list(1, 1)[0]
	if !r.LastTime.After(late) || !r.FirstTime.Equal(early) || !strings.Contains(r.Hops, b.IP) {
		t.Fatalf("lost observation history: %+v", r)
	}
	save(1, "unicom", d.IP, []model.RouteHop{a, {Hop: 2, IP: "192.0.2.20"}, d})
	save(1, "unicom", d.IP, sparse) // 两条路径都可能匹配，不能把它们合并
	list(1, 3)
	save(1, "unicom", d.IP, []model.RouteHop{a, b, {Hop: 4, IP: d.IP}})
	save(1, "telecom", d.IP, full)
	save(1, "unicom", "192.0.2.100", full)
	save(1, "unicom", "192.0.2.100", sparse)
	save(1, "unicom", "192.0.2.100", sparse)
	list(1, 7)
	save(2, "unicom", d.IP, sparse)
	save(2, "unicom", d.IP, full)
	if !strings.Contains(list(2, 1)[0].Hops, b.IP) {
		t.Fatal("more complete observation was not retained")
	}
}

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
