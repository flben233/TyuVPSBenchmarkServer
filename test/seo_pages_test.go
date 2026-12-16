package test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"VPSBenchmarkBackend/internal/common"
	"VPSBenchmarkBackend/internal/deals/model"
	"VPSBenchmarkBackend/internal/deals/response"
	"VPSBenchmarkBackend/internal/deals/store"
	_ "VPSBenchmarkBackend/internal/report"
	rm "VPSBenchmarkBackend/internal/report/model"
	reports "VPSBenchmarkBackend/internal/report/store"
	"github.com/gin-gonic/gin"
)

func TestPublicCatalogAndReportLinks(t *testing.T) {
	t.Setenv("DEALS_ENABLED", "0")
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check(common.InitDB(filepath.Join(t.TempDir(), "public.db")))
	db := common.GetDB()
	sqlDB, err := db.DB()
	check(err)
	t.Cleanup(func() { sqlDB.Close() })
	catalog, err := store.Open(db)
	check(err)
	router := gin.New()
	common.InitRouter("/api", router)
	get := func(path string, status int, out any) string {
		t.Helper()
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/deals/"+path, nil))
		if rec.Code != status {
			t.Fatalf("%s: status %d, want %d", path, rec.Code, status)
		}
		if out != nil {
			var body struct{ Data json.RawMessage }
			check(json.Unmarshal(rec.Body.Bytes(), &body))
			check(json.Unmarshal(body.Data, out))
		}
		return rec.Body.String()
	}
	save := func(id, link string) {
		r := rm.BenchmarkResult{ReportID: id, Link: link, Title: id, Time: "2026-01-02 03:04:05",
			SpdTest: []rm.SpeedtestResults{}, BestTrace: []rm.BestTraceResult{}}
		check(reports.SaveReport(&r, nil, nil, &rm.InfoIndex{ReportID: id}, nil))
	}
	save("before", "https://billing.vendor.co.uk/plan")
	v := model.Vendor{ID: "a", Name: "Example", Host: "vendor.co.uk", Hosts: []string{"confirmed.net"}, Discovered: []string{"unknown.net"}}
	ctx := context.Background()
	check(catalog.SaveVendor(ctx, 0, "register", v, ""))
	save("after", "https://shop.confirmed.net/")
	save("unknown", "https://unknown.net/?url=https://vendor.co.uk/")
	var merchant response.MerchantPage
	get("merchants/vendor.co.uk", 200, &merchant)
	if merchant.Merchant.ReportCount != 2 || merchant.Total != 0 {
		t.Fatalf("report-only merchant: %+v", merchant)
	}
	r, err := reports.GetReportByID("before")
	check(err)
	if r.Merchant == nil || r.Merchant.ID != "a" || r.Merchant.ReportCount != 2 {
		t.Fatalf("missing backfill: %+v", r.Merchant)
	}
	second := model.Vendor{ID: "b", Name: "Other", Host: "other.net", Hosts: []string{"portal.confirmed.net"}}
	check(catalog.SaveVendor(ctx, 0, "register", second, ""))
	r, err = reports.GetReportByID("after")
	check(err)
	if r.MerchantID != "" {
		t.Fatal("ambiguous registered domain was auto-matched")
	}
	second.Hosts = nil
	check(catalog.SaveVendor(ctx, 0, "edit", second, ""))
	get("merchants/other.net", 404, nil)
	check(reports.UpdateReport("after", nil, "", &second.ID))
	check(reports.UpdateReport("after", nil, "", nil))
	check(reports.SyncMerchants(db, "", ""))
	r, err = reports.GetReportByID("after")
	check(err)
	if r.MerchantID != "b" || !r.MerchantManual {
		t.Fatal("auto-matching overrode manual association")
	}
	empty := ""
	check(reports.UpdateReport("after", nil, "", &empty))
	r, err = reports.GetReportByID("after")
	check(err)
	if r.MerchantID != v.ID || r.MerchantManual {
		t.Fatal("clearing manual association did not restore domain matching")
	}
	check(reports.UpdateReport("unknown", nil, "", &second.ID))
	v.Hosts = append(v.Hosts, second.Host)
	check(catalog.SaveVendor(ctx, 0, "merge", v, second.ID))
	get("merchants/other.net", 200, &merchant)
	if merchant.Merchant.Host != v.Host || merchant.Merchant.ReportCount != 3 {
		t.Fatal("merge did not preserve report links")
	}

	now := time.Now().UTC()
	for i, state := range []string{model.Active, model.Stock, model.Ended, model.Removed, model.Hidden, model.Stopped, model.Active, model.Ended, model.Stopped} {
		c := model.Campaign{ID: uint(i + 1), Key: fmt.Sprint(i), MerchantID: v.ID, Merchant: v.Name, Title: "test", State: state, FirstSeen: now, Changed: now, Confirmed: now}
		if c.ID == 7 {
			c.Confirmed = now.Add(-31 * 24 * time.Hour)
		}
		if c.ID == 9 {
			c.MergedInto = 1
		}
		check(db.Create(&c).Error)
		if c.MergedInto == 0 {
			o := model.Offer{Key: c.Key, CampaignID: c.ID, MerchantID: v.ID, Terms: model.OfferTerms{Plan: "test", Price: "10", PurchaseURL: "https://vendor.co.uk/order"}}
			if c.ID == 8 {
				o.Terms.Price = ""
			}
			check(db.Create(&o).Error)
			if c.ID == 1 {
				check(db.Create(&model.SourceEvidence{DealID: o.ID, Kind: "email", Key: "email", Name: "official",
					URL: "private-location", Quote: "private-text", View: "private-view", Author: "private-author"}).Error)
			}
		}
	}
	get("merchants/vendor.co.uk", 200, &merchant)
	if merchant.Total != 3 || len(merchant.Deals) != 3 || merchant.Deals[0].ID != 1 {
		t.Fatalf("merchant page leaked hidden deals: %d", merchant.Total)
	}
	get("merchants/vendor.co.uk?page=2", 404, nil)
	get("merchants/bad.example", 404, nil)
	for _, id := range []string{"4", "5", "6", "7", "8", "999", "invalid"} {
		get(id, 404, nil)
	}
	for _, id := range []string{"2", "3"} {
		if strings.Contains(get(id, 200, nil), "/order") {
			t.Fatalf("non-active deal %s has a checkout link", id)
		}
	}
	var deal response.Deal
	if strings.Contains(get("9", 200, &deal), "private-") {
		t.Fatal("private email evidence exposed")
	}
	if deal.ID != 1 || deal.MerchantHost != v.Host || deal.ReportCount != 3 || len(deal.Reports) != 3 {
		t.Fatalf("bad merge destination: %+v", deal)
	}
	var pages []response.PageLink
	get("sitemap", 200, &pages)
	if len(pages) != 7 {
		t.Fatalf("expected three reports, three campaigns, one merchant: %+v", pages)
	}
	for _, p := range pages {
		if p.LastMod == nil || p.LastMod.IsZero() {
			t.Fatalf("missing timestamp for %s", p.Loc)
		}
	}
}

func TestReportImageLinks(t *testing.T) {
	t.Setenv("DEALS_ENABLED", "0")
	if err := common.InitDB(filepath.Join(t.TempDir(), "report.db")); err != nil {
		t.Fatal(err)
	}
	db, err := common.GetDB().DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	r := gin.New()
	common.InitRouter("/api", r)
	const png = "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="
	report := rm.BenchmarkResult{ReportID: "image", Itdog: &rm.ItdogResult{Ping: png, Route: []string{png, "data:image/png;base64,Zm9v"}}}
	if err := reports.SaveReport(&report, nil, nil, &rm.InfoIndex{ReportID: report.ReportID}, nil); err != nil {
		t.Fatal(err)
	}
	get := func(path string, status int) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/report/data/"+path, nil))
		if rec.Code != status {
			t.Fatalf("%s: got HTTP %d, want %d", path, rec.Code, status)
		}
		return rec
	}
	get("details?id=missing", 404)
	if !strings.Contains(get("details?id=image", 200).Body.String(), png) {
		t.Fatal("legacy response lost inline screenshot")
	}
	var body struct{ Data rm.BenchmarkResult }
	if err := json.Unmarshal(get("details?id=image&images=links", 200).Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Data.Itdog.Ping != "/api/report/data/image?id=image&index=0" || body.Data.Itdog.Route[0] != "/api/report/data/image?id=image&index=1" {
		t.Fatal("wrong screenshot links")
	}
	for _, i := range []string{"0", "1"} {
		rec := get("image?id=image&index="+i, 200)
		if http.DetectContentType(rec.Body.Bytes()) != "image/png" || rec.Header().Get("Content-Type") != "image/png" {
			t.Fatal("invalid image response")
		}
	}
	for _, i := range []string{"-1", "2", "3", "invalid"} {
		get("image?id=image&index="+i, 404)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	get("details?id=image", 500)
}
