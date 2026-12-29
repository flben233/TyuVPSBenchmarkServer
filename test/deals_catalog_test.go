package test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"VPSBenchmarkBackend/internal/deals/handler"
	"VPSBenchmarkBackend/internal/deals/model"
	"VPSBenchmarkBackend/internal/deals/request"
	"VPSBenchmarkBackend/internal/deals/service"
	"VPSBenchmarkBackend/internal/deals/store"
	"gorm.io/gorm"
)

/*
TestDealsCatalogMCP
@Description 通过实际 MCP 请求校验注册域、分页、历史状态、鉴权及敏感字段隔离。
@Create OpenCode 2026-12-15
@Param t *testing.T 测试上下文
*/
func TestDealsCatalogMCP(t *testing.T) {
	db := openDealsTestDB(t)
	if _, err := store.Open(db); err != nil {
		t.Fatal(err)
	}
	for _, row := range []any{
		&model.Vendor{ID: "shop", Host: "billing.shop.test", Name: "shop"},
		&model.Campaign{ID: 11, Key: "old", MerchantID: "shop", Title: "Storage", Revision: 3, State: model.Removed},
		&model.SourceEvidence{DealID: 1, Key: "email", URL: "email:private", Kind: "email", Quote: "private"},
		&model.SourceEvidence{DealID: 1, Key: "page", URL: "https://shop.test/deal", Kind: "website", Author: "private"},
	} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	for n := 1; n <= 21; n++ {
		o := model.Offer{ID: uint(n), CampaignID: 11, MerchantID: "shop", Key: fmt.Sprint(n), AffiliateURL: "private",
			Terms: model.OfferTerms{Coupon: "SAVE", Plan: fmt.Sprintf("Plan %d", n), Conditions: "annual"}}
		if err := db.Create(&o).Error; err != nil {
			t.Fatal(err)
		}
	}
	h := handler.CatalogMCP(db, "internal")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/internal/deals/mcp", nil))
	if w.Code != 401 {
		t.Fatalf("anonymous: %d", w.Code)
	}
	// 走真实协议，避免测试只验证数据库查询而漏掉序列化。
	call := func(name, args string) store.CatalogPage {
		t.Helper()
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, name, args)
		req := httptest.NewRequest("POST", "/internal/deals/mcp", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer internal")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		var response struct {
			Result struct{ StructuredContent store.CatalogPage }
		}
		if w.Code != 200 || strings.Contains(w.Body.String(), "private") || json.Unmarshal(w.Body.Bytes(), &response) != nil || response.Result.StructuredContent.Domain == "" {
			t.Fatal(w.Body.String())
		}
		return response.Result.StructuredContent
	}
	summary := call("search_campaigns", `{"domain":"www.shop.test","coupon":"save","source_url":"https://shop.test/deal"}`)
	if summary.Domain != "shop.test" || summary.Latest != 11 || len(summary.Campaigns) != 1 {
		t.Fatalf("%+v", summary)
	}
	c := summary.Campaigns[0]
	if c.State != model.Removed || c.Revision != 3 || c.Count != 21 || len(c.Options) != 3 || c.Options[0].Coupon != "SAVE" || len(c.Sources) != 1 {
		t.Fatalf("%+v", c)
	}
	details := call("get_campaign", `{"domain":"shop.test","campaign_id":11,"page":2}`)
	if len(details.Campaigns) != 1 || len(details.Campaigns[0].Options) != 1 || details.Campaigns[0].Options[0].Conditions != "annual" || details.Campaigns[0].Options[0].ID != 21 {
		t.Fatalf("%+v", details)
	}
	other := call("get_campaign", `{"domain":"other.test","campaign_id":11}`)
	if len(other.Campaigns) != 0 {
		t.Fatal("cross-merchant catalog read")
	}
}

/*
TestDealsCatalogConsolidation
@Description 历史归并预览只读，执行后保留冲突证据、历史及拦截旧活动的业务键。
@Create OpenCode 2026-12-15
@Param t *testing.T 测试上下文
*/
func TestDealsCatalogConsolidation(t *testing.T) {
	ctx, db := context.Background(), openDealsTestDB(t)
	s, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	for _, i := range []uint{1, 2, 3} {
		key := fmt.Sprint(i)
		for _, row := range []any{
			&model.Campaign{ID: i, MerchantID: "shop", Key: key, State: model.Active, Revision: 7},
			&model.Offer{ID: i, CampaignID: i, MerchantID: "shop", Key: key, Terms: model.OfferTerms{Plan: "VPS", Coupon: "SAVE"}},
			&model.SourceEvidence{DealID: i, Key: "same", Quote: key},
			&model.PricePoint{OfferID: i, CampaignID: i, Comparison: key},
		} {
			if err := db.Create(row).Error; err != nil {
				t.Fatal(err)
			}
		}
	}
	r := request.Manage{Action: "consolidate", ID: 1, Duplicates: map[uint]uint{2: 1, 3: 1}, Revisions: map[uint]uint{1: 7, 2: 7, 3: 7}}
	if err := s.Manage(ctx, 1, r); err != nil {
		t.Fatal(err)
	}
	r.Apply = true
	r.Revisions[3] = 6
	if s.Manage(ctx, 1, r) == nil {
		t.Fatal("accepted stale merge")
	}
	var n int64
	if db.Model(&model.Offer{}).Count(&n).Error != nil || n != 3 {
		t.Fatal("preview or rejected merge changed data")
	}
	r.Revisions[3] = 7
	if err := s.Manage(ctx, 1, r); err != nil {
		t.Fatal(err)
	}
	for _, query := range []*gorm.DB{
		db.Model(&model.PricePoint{}).Where("offer_id=1 AND campaign_id=1"),
		db.Model(&model.SourceEvidence{}).Where("deal_id=1"),
	} {
		if query.Count(&n).Error != nil || n != 3 {
			t.Fatal("historical record lost")
		}
	}
	if db.Model(&model.Campaign{}).Where("state=? AND revision=8", model.Stopped).Count(&n).Error != nil || n != 2 {
		t.Fatal("old campaigns still tracked")
	}
	if db.Model(&model.Audit{}).Count(&n).Error != nil || n != 1 {
		t.Fatal("audit missing")
	}
}

/*
TestDealsCatalogPublication
@Description 回放同一促销页反复改变标题、商品标识、价格、新套餐与过期引用。
@Create OpenCode 2026-12-15
@Param t *testing.T 测试上下文
*/
func TestDealsCatalogPublication(t *testing.T) {
	db := openDealsTestDB(t)
	ctx := context.Background()
	const page = "https://shop.test/sale"
	var output string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, action, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/internal/deals/tasks/"), "/")
		switch {
		case r.Method == "POST":
			w.WriteHeader(202)
		case action == "result":
			var task model.AgentTask
			if err := db.First(&task, "id = ?", id).Error; err != nil {
				t.Error(err)
				return
			}
			fmt.Fprintf(w, `{"catalog":{"shop.test":1},"documents":[{"url":%q,"text":"Storage plans"}],"results":[{"item_id":%q,"status":"accepted","offers":%s}]}`, page, task.Items[0].ID, output)
		default:
			fmt.Fprintf(w, `{"id":%q,"state":"succeeded"}`, id)
		}
	}))
	defer api.Close()
	revision := 0
	client := &http.Client{Transport: dealsTransport(func(req *http.Request) (*http.Response, error) {
		revision++
		return &http.Response{StatusCode: http.StatusOK, Request: req, Body: io.NopCloser(strings.NewReader(fmt.Sprintf("<main>Storage plans rev %d</main>", revision)))}, nil
	})}
	p, err := service.Open(db, service.Settings{Sources: []service.Source{{ID: "shop", Name: "Shop", Kind: "page", URL: page}}}, api.URL, "internal", client)
	if err != nil {
		t.Fatal(err)
	}
	var v model.Vendor
	if err = db.First(&v).Error; err != nil {
		t.Fatal(err)
	}
	months := 12
	now := time.Now().UTC()
	for _, row := range []any{
		&model.Campaign{ID: 1, Key: "original", MerchantID: v.ID, Title: "Storage", Revision: 3, State: model.Active, FirstSeen: now},
		&model.Offer{ID: 1, Key: "pid-key", ProductID: "pid:156", MerchantID: v.ID, CampaignID: 1, Terms: model.OfferTerms{Plan: "STORAGE-1T", Coupon: "SALE", Price: "48", Currency: "USD", BillingMonths: &months}},
		&model.PricePoint{OfferID: 1, CampaignID: 1, Price: "48", At: now},
	} {
		if err := db.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	publish := func(data string) {
		t.Helper()
		now = now.Add(time.Hour)
		output = data
		p.Collect(ctx, now)
		if err := p.Publish(ctx, now); err != nil {
			t.Fatal(err)
		}
		syncTasks(t, p)
	}
	const existing = `{"campaign_id":1,"offer_id":1,"campaign_revision":3,"campaign":"Other title","merchant":"Shop","plan":"Storage 1T","sku":"STORAGE-1T","coupon":"SALE","price":"47","currency":"USD","billing_months":12,"evidence_url":"https://shop.test/sale"}`
	const fresh = `{"campaign_id":1,"campaign_revision":3,"campaign":"Specials","merchant":"Shop","plan":"STORAGE-2T","coupon":"SALE","price":"88","currency":"USD","billing_months":12,"evidence_url":"https://shop.test/sale"}`
	publish("[" + existing + "," + fresh + "]")
	// 同一活动在一次发布中更新两个套餐，两个 ID 都来自版本 3。
	var rows []model.Offer
	if err = db.Order("id").Find(&rows).Error; err != nil || len(rows) != 2 || rows[0].Terms.Price != "47" || rows[0].ProductID != "pid:156" || rows[1].CampaignID != 1 {
		t.Fatalf("%+v %v", rows, err)
	}
	unchanged := strings.Replace(existing, `"campaign_revision":3`, `"campaign_revision":5,"unchanged":true`, 1)
	publish("[" + unchanged + "]")
	publish("[" + strings.Replace(existing, `"47"`, `"1"`, 1) + "]")
	var c model.Campaign
	var n int64
	if db.First(&c).Error != nil || c.Revision != 5 || c.Title != "Storage" || db.Model(&model.PricePoint{}).Count(&n).Error != nil || n != 3 {
		t.Fatalf("campaign=%+v history=%d", c, n)
	}
	if db.Model(&model.AgentTask{}).Where("state = 'partial'").Count(&n).Error != nil || n != 1 {
		t.Fatalf("stale reference must retry, partial=%d", n)
	}
}
