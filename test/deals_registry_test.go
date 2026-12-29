package test

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	authmodel "VPSBenchmarkBackend/internal/auth/model"
	"VPSBenchmarkBackend/internal/common"
	"VPSBenchmarkBackend/internal/config"
	"VPSBenchmarkBackend/internal/deals/model"
	"VPSBenchmarkBackend/internal/deals/request"
	"VPSBenchmarkBackend/internal/deals/service"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
)

/*
TestDealsRegistryUpload
@Description 验证真实路由鉴权、清单事务回滚、热替换与 SQLite 恢复。
@Create OpenCode 2026-12-12 20:11:26
@Param t *testing.T 测试上下文
@Modify description 验证 max 思考强度在重启和任务投递后仍然生效。
*/
func TestDealsRegistryUpload(t *testing.T) {
	t.Setenv("DEALS_ENABLED", "0")
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.json")
	if err := os.WriteFile(cfg, []byte(`{"jwtSecret":"test-only"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := config.Load(cfg); err != nil {
		t.Fatal(err)
	}
	if err := common.InitDB(filepath.Join(dir, "deals.db")); err != nil {
		t.Fatal(err)
	}
	db := common.GetDB()
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sqlDB.Close() })
	if err = db.Create(&[]authmodel.User{{ID: 11, GroupID: 1}, {ID: 22, GroupID: 2}}).Error; err != nil {
		t.Fatal(err)
	}
	router := gin.New()
	common.InitRouter("/api", router)
	serve := func(user int64, req *http.Request, want int) string {
		t.Helper()
		token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"github_id": user}).SignedString([]byte(config.Get().JwtSecret))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s expected %d got %d: %s", req.Method, want, rec.Code, rec.Body)
		}
		return rec.Body.String()
	}
	const endpoint = "/api/admin/deals/sources"
	call := func(user int64, content string, want int) string {
		t.Helper()
		req := httptest.NewRequest("GET", endpoint, nil)
		if content != "" {
			var body bytes.Buffer
			w := multipart.NewWriter(&body)
			f, err := w.CreateFormFile("file", "sources.json")
			if err != nil {
				t.Fatal(err)
			}
			if _, err = io.WriteString(f, content); err != nil {
				t.Fatal(err)
			}
			if err = w.Close(); err != nil {
				t.Fatal(err)
			}
			req = httptest.NewRequest("POST", endpoint, &body)
			req.Header.Set("Content-Type", w.FormDataContentType())
		}
		return serve(user, req, want)
	}
	const empty = `{"merchants":[],"sources":[]}`
	const initial = `{"merchants":[{"id":"shop","name":"Shop","hosts":["shop.test"]}],"sources":[{"kind":"page","id":"sale","name":"Sale","url":"https://shop.test/","merchant":"shop","item_selector":".card","index_url":"https://shop.test/","browser":true,"cart":true,"views":{"annual":"button.year"},"workflow":"annual"}]}`
	call(11, "", 403)
	call(11, initial, 403)
	start, err := service.ParseSettings([]byte(call(22, "", 200)))
	if err != nil || len(start.Sources)+len(start.Merchants) != 0 {
		t.Fatalf("expected empty registry: %+v %v", start, err)
	}
	call(22, initial, 200)
	saved := call(22, "", 200)
	if strings.Contains(saved, `"merchants"`) || strings.Contains(saved, `"merchant"`) {
		t.Fatalf("legacy merchant configuration leaked into export: %s", saved)
	}
	for _, legacy := range []string{`"index_url"`, `"browser"`, `"cart"`, `"views"`, "button.year"} {
		if strings.Contains(saved, legacy) {
			t.Fatalf("legacy source field %s leaked into export: %s", legacy, saved)
		}
	}
	ctx := context.Background()
	setEffort := func(user int64, effort string, want int) {
		t.Helper()
		req := httptest.NewRequest("POST", "/api/admin/deals", strings.NewReader(`{"action":"reasoning","key":"`+effort+`"}`))
		req.Header.Set("Content-Type", "application/json")
		serve(user, req, want)
	}
	setEffort(11, "high", 403)
	setEffort(22, "high", 200)
	setEffort(22, "max", 200)
	setEffort(22, "invalid", 400)
	if err = service.Manage(ctx, 22, request.Manage{Action: "source", Key: "sale", Disabled: true}); err != nil {
		t.Fatal(err)
	}
	if err = db.Create(&model.Candidate{SourceID: "sale", Key: "stale", Hash: "old"}).Error; err != nil {
		t.Fatal(err)
	}
	if err = db.Create(&model.Vendor{ID: "ai", Host: "other.test", Name: "Other"}).Error; err != nil {
		t.Fatal(err)
	}
	call(22, strings.Repeat(" ", 1<<20+1), 413)
	for _, bad := range []string{
		`{}`, initial + empty,
		strings.Replace(initial, ".card", "[", 1),
		strings.Replace(initial, "item_selector", "itemselector", 1),
		strings.Replace(initial, `"merchant":"shop"`, `"cart":true,"forum":"shared"`, 1),
		strings.Replace(initial, `"hosts":`, `"public_params":["session_id"],"hosts":`, 1),
		strings.Replace(initial, `["shop.test"]`, `["shop.test","other.test"]`, 1),
		// 第一条商家已写入，但第二条试图重绑现有 ID，整个事务必须回滚。
		`{"merchants":[{"id":"extra","name":"Extra","hosts":["extra.test"]},{"id":"shop","name":"Conflict","hosts":["wrong.test"]}],"sources":[]}`,
	} {
		call(22, bad, 400)
	}
	call(22, saved, 200)
	if err = service.InitializeDeals(""); err != nil {
		t.Fatal(err)
	}
	if got := call(22, "", 200); got != saved || strings.Contains(got, "button.year") {
		t.Fatalf("lost or exposed legacy registry: %s", got)
	}
	overview, err := service.AdminOverview(ctx)
	if err != nil || overview.ReasoningEffort != "max" || len(overview.Merchants) != 2 || len(overview.Sources) != 1 || !overview.Sources[0].State.Disabled || overview.Sources[0].Pending != 1 {
		t.Fatalf("failed import or identical reupload changed state: %+v %v", overview, err)
	}
	call(22, strings.Replace(initial, ".card", ".offer", 1), 200)
	if err = service.InitializeDeals(""); err != nil {
		t.Fatal(err)
	}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			Effort string `json:"reasoning_effort"`
		}
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil || input.Effort != "max" {
			t.Error("queued task lost its reasoning override")
		}
		w.WriteHeader(http.StatusUnprocessableEntity)
	}))
	defer api.Close()
	p, err := service.Open(db, service.Settings{}, api.URL, "internal", htmlClient(`<main><div class="offer">Sale $10</div></main>`))
	if err != nil {
		t.Fatal(err)
	}
	if err = service.Manage(ctx, 22, request.Manage{Action: "source", Key: "sale", Disabled: false}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	p.Collect(ctx, now)
	if err = p.Publish(ctx, now); err != nil {
		t.Fatal(err)
	}
	var task model.AgentTask
	if err = db.First(&task).Error; err != nil || task.Kind != "discover" || !bytes.Contains(task.Payload, []byte(`"reasoning_effort":"max"`)) {
		t.Fatalf("new task did not inherit saved effort: %v", err)
	}
	setEffort(22, "default", 200)
	syncTasks(t, p)
	if err = service.Manage(ctx, 22, request.Manage{Action: "retry", Key: task.ID}); err != nil {
		t.Fatal(err)
	}
	var retry model.AgentTask
	if err = db.Where("parent = ?", task.ID).First(&retry).Error; err != nil || bytes.Contains(retry.Payload, []byte("reasoning_effort")) {
		t.Fatalf("retry did not revert to deployment default: %v", err)
	}
	if err = service.Manage(ctx, 22, request.Manage{Action: "source", Key: "sale", Disabled: true}); err != nil {
		t.Fatal(err)
	}
	call(22, initial, 200)
	overview, err = service.AdminOverview(ctx)
	if err != nil || overview.ReasoningEffort != "default" || !overview.Sources[0].State.Disabled || overview.Sources[0].Pending != 0 || overview.Audit[0].Actor != 22 {
		t.Fatalf("workflow replacement did not invalidate old candidate: %+v %v", overview, err)
	}
	call(22, empty, 200)
	overview, err = service.AdminOverview(ctx)
	if err != nil || len(overview.Sources) != 0 || len(overview.Merchants) != 2 {
		t.Fatalf("removed source still active or vendor deleted: %+v %v", overview, err)
	}
	// 编辑与合并后，旧清单不得覆盖后台资料，原商家的活动仍使用原 ID。
	manage := func(r request.Manage) {
		t.Helper()
		if err := service.Manage(ctx, 22, r); err != nil {
			t.Fatal(err)
		}
	}
	manage(request.Manage{Action: "create", Key: "ai", Title: "Sale", URL: "https://other.test/sale"})
	var campaign model.Campaign
	if err := db.First(&campaign).Error; err != nil {
		t.Fatal(err)
	}
	rule := &model.AffiliateRule{URL: "https://shop.test/p?pid=2&aff=ours", Rule: "保留商品编号替换 aff"}
	manage(request.Manage{Action: "profile", Key: "shop", Merchant: "Renamed", Affiliate: rule, Hosts: []string{"cart.shop.test"}, Aliases: []string{"Store"}, ForumAccounts: map[string][]string{"let": {"shop"}}})
	if err := service.Manage(ctx, 22, request.Manage{Action: "profile", Key: "ai", Merchant: "Other", Hosts: []string{"cart.shop.test"}}); err == nil {
		t.Fatal("accepted conflicting host")
	}
	manage(request.Manage{Action: "merge", Key: "ai", Target: "shop"})
	call(22, initial, 200)
	if err := service.InitializeDeals(""); err != nil {
		t.Fatal(err)
	}
	overview, err = service.AdminOverview(ctx)
	if err != nil || len(overview.Merchants) != 1 {
		t.Fatalf("merge: %+v %v", overview, err)
	}
	v := overview.Merchants[0]
	if v.ID != "shop" || v.Name != "Renamed" || len(v.Hosts) != 2 || len(v.Aliases) != 2 || len(v.ForumAccounts["let"]) != 1 || v.Affiliate == nil || *v.Affiliate != *rule {
		t.Fatalf("profile not retained: %+v", v)
	}
	if err := db.First(&campaign, campaign.ID).Error; err != nil || campaign.MerchantID != "shop" || campaign.Merchant != "Renamed" {
		t.Fatalf("lost original campaign: %+v %v", campaign, err)
	}
	// 分页只返回摘要；商家计数不随筛选变化，管理员可按需展开隐藏和终态活动。
	manage(request.Manage{Action: "create", Key: "shop", Title: "Sale 100%", Conditions: "annual", URL: "https://shop.test/sale"})
	manage(request.Manage{Action: "create", Key: "shop", Title: "Sale 1000"})
	const list = "/api/admin/deals/campaigns"
	get := func(path string) *http.Request { return httptest.NewRequest("GET", path, nil) }
	serve(11, get(list), 403)
	serve(11, get(list+"/1"), 403)
	serve(22, get(list+"?page_size=200"), 400)
	serve(22, get(list+"/99999"), 404)
	var page common.PaginatedResponse[[]model.Campaign]
	raw := serve(22, get(list+"?source=manual&state=active&page=2&page_size=1"), 200)
	if err = json.Unmarshal([]byte(raw), &page); err != nil || page.Total != 3 || len(page.Data) != 1 || page.Data[0].Title != "Sale 100%" || strings.Contains(raw, "annual") {
		t.Fatalf("unexpected page: %s", raw)
	}
	id := page.Data[0].ID
	manage(request.Manage{Action: "remove", ID: id})
	raw = serve(22, get(list+"?q=100%25&state=removed"), 200)
	if err = json.Unmarshal([]byte(raw), &page); err != nil || page.Total != 1 || len(page.Data) != 1 || page.Data[0].ID != id {
		t.Fatalf("unexpected filtered page: %s", raw)
	}
	if detail := serve(22, get(list+"/"+strconv.Itoa(int(id))), 200); !strings.Contains(detail, "annual") || !strings.Contains(detail, "shop.test/sale") {
		t.Fatalf("missing evidence: %s", detail)
	}
	overview, err = service.AdminOverview(ctx)
	if err != nil || overview.Merchants[0].Tracking != 2 {
		t.Fatalf("unexpected merchant totals: %+v %v", overview, err)
	}
	// 注册、确认统一通过商家维护入口生效。
	manage(request.Manage{Action: "register", Merchant: "Sample", Host: "sample.test"})
	if err := db.Create(&model.Vendor{ID: "auto:promote.test", Host: "promote.test", Name: "Promote"}).Error; err != nil {
		t.Fatal(err)
	}
	manage(request.Manage{Action: "promote", Key: "auto:promote.test"})
	var promoted model.Vendor
	if err := db.Where("host = ?", "promote.test").First(&promoted).Error; err != nil || !promoted.Managed || !promoted.Manual {
		t.Fatalf("promotion failed: %+v %v", promoted, err)
	}
}

/*
TestDealsSourceLegacyCleanup
@Description 旧导出字段导入时忽略且不再导出，RSS 旧选择器清空，页面选择器保留。
@Create OpenCode 2026-12-22
@Param t *testing.T 测试上下文
*/
func TestDealsSourceLegacyCleanup(t *testing.T) {
	raw := `{"sources":[` +
		`{"id":"news","kind":"rss","name":"News","url":"https://news.test/feed","hosts":["www.news.test"],"content_selector":".post","item_selector":"a","index_url":"https://news.test/","browser":true,"cart":true,"views":{"annual":"button.year"},"workflow":"extract"},` +
		`{"id":"sale","kind":"page","name":"Sale","url":"https://shop.test/sale","content_selector":"#plans","item_selector":".card"}]}`
	settings, err := service.ParseSettings([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(settings)
	if err != nil {
		t.Fatal(err)
	}
	for _, legacy := range []string{`"index_url"`, `"browser"`, `"cart"`, `"views"`, "button.year"} {
		if strings.Contains(string(encoded), legacy) {
			t.Fatalf("legacy field %s leaked into export: %s", legacy, encoded)
		}
	}
	if settings.Sources[0].ContentSelector != "" || settings.Sources[0].ItemSelector != "" {
		t.Fatalf("RSS selectors kept: %+v", settings.Sources[0])
	}
	if settings.Sources[1].ContentSelector != "#plans" || settings.Sources[1].ItemSelector != ".card" {
		t.Fatalf("page selectors lost: %+v", settings.Sources[1])
	}
	// 旧字段被容忍，但其他未知字段仍需严格拒绝。
	if _, err := service.ParseSettings([]byte(strings.Replace(raw, `"content_selector":".post"`, `"contentselector":".post"`, 1))); err == nil {
		t.Fatal("accepted unknown source field")
	}
}

/*
TestDealsLegacyMerchantLinks
@Description 旧社区报价按唯一购买域名恢复商家，多域名、共用短链或无链接时不猜测归属。
@Create OpenCode 2026-12-14
@Param t *testing.T 测试上下文
*/
func TestDealsLegacyMerchantLinks(t *testing.T) {
	db := openDealsTestDB(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	_, err := service.Open(db, service.Settings{Sources: []service.Source{{ID: "forum", Name: "Forum", Kind: "rss", URL: "https://forum.test/feed"}}}, "", "", nil)
	must(err)
	// 模拟已经完成来源迁移，但活动仍使用名称键的开发库。
	for _, row := range [][3]string{
		{"one", "Shop", "https://www.shop.test/checkout?sku=1"},
		{"two", "Shop", "https://shop.test/plan"},
		{"three", "Mixed", "https://a.test/store"},
		{"four", "Mixed", "https://b.test/store"},
		{"five", "Unknown", ""},
		{"six", "Short", "https://bit.ly/path"},
	} {
		c := model.Campaign{Key: row[0], Merchant: row[1], MerchantID: strings.ToLower(row[1]), State: model.Active}
		must(db.Create(&c).Error)
		must(db.Create(&model.Offer{Key: row[0], CampaignID: c.ID, Merchant: c.Merchant, MerchantID: c.MerchantID, Terms: model.OfferTerms{PurchaseURL: row[2]}}).Error)
	}
	for range 2 {
		_, err = service.Open(db, service.Settings{}, "", "", nil)
		must(err)
		var vendors []model.Vendor
		must(db.Find(&vendors).Error)
		if len(vendors) != 1 || vendors[0].Name != "Shop" || vendors[0].Manual || vendors[0].Managed || vendors[0].Affiliate != nil {
			t.Fatalf("unexpected profiles: %+v", vendors)
		}
		var count int64
		must(db.Table("deals_campaigns c").Joins("JOIN deals_offers o ON o.campaign_id=c.id AND o.merchant_id=c.merchant_id").Where("c.merchant_id=? AND c.key=o.key AND c.key IN ?", vendors[0].ID, []string{"one", "two"}).Count(&count).Error)
		if count != 2 {
			t.Fatalf("expected both historical records to remain linked, got %d", count)
		}
	}
}

/*
TestDealsRegistrableMerchantMigration
@Description 子域自动档案归并后保留活动、价格键、旧推广样例和禁用状态，重启不重复迁移。
@Create OpenCode 2026-12-15
@Param t *testing.T 测试上下文
*/
func TestDealsRegistrableMerchantMigration(t *testing.T) {
	db := openDealsTestDB(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const oldID, rootID = "auto:billing.vendor.co.uk", "auto:vendor.co.uk"
	_, err := service.Open(db, service.Settings{}, "", "", nil)
	must(err)
	must(db.Create(&model.Vendor{ID: rootID, Name: "Vendor", Host: "vendor.co.uk", Manual: true}).Error)
	must(db.Create(&model.Vendor{ID: oldID, Name: "Billing", Host: "billing.vendor.co.uk", Disabled: true}).Error)
	must(db.Exec(`UPDATE deals_vendors SET affiliate=? WHERE id=?`, `{"example_product":"https://vendor.co.uk/p","example_result":"https://vendor.co.uk/p?aff=1"}`, oldID).Error)
	c := model.Campaign{MerchantID: oldID, Key: "original", State: model.Active}
	must(db.Create(&c).Error)
	o := model.Offer{MerchantID: oldID, Key: "option", CampaignID: c.ID}
	must(db.Create(&o).Error)
	must(db.Create(&model.PricePoint{OfferID: o.ID, CampaignID: c.ID, Comparison: `["auto:billing.vendor.co.uk","sku"]`, Price: "8"}).Error)
	settings := service.Settings{Sources: []service.Source{
		{ID: "shop", Name: "Shop", Kind: "page", URL: "https://shop.vendor.co.uk/sale"},
		{ID: "news", Name: "News", Kind: "email", Senders: []string{"news@mail.vendor.co.uk"}},
	}}
	for range 2 {
		_, err = service.Open(db, settings, "", "", nil)
		must(err)
		var vendors []model.Vendor
		must(db.Find(&vendors).Error)
		if len(vendors) != 1 {
			t.Fatalf("duplicate vendors: %+v", vendors)
		}
		v := vendors[0]
		if v.ID != rootID || !v.Manual || !v.Disabled || len(v.Sources) != 2 || len(v.PreviousIDs) != 1 || v.PreviousIDs[0] != oldID || v.Affiliate == nil || v.Affiliate.URL != "https://vendor.co.uk/p?aff=1" || v.Affiliate.Rule == "" {
			t.Fatalf("bad profile: %+v", v)
		}
		var price model.PricePoint
		must(db.First(&price).Error)
		must(db.First(&c, c.ID).Error)
		must(db.First(&o, o.ID).Error)
		if c.MerchantID != rootID || o.MerchantID != rootID || c.Key != "original" || c.Revision != 1 || o.Key != "option" || price.OfferID != o.ID || price.Comparison != `["auto:vendor.co.uk","sku"]` {
			t.Fatalf("lost historical association: %+v %+v %+v", c, o, price)
		}
	}
}

/*
TestDealsLegacyRegistryMigration
@Description 从旧库恢复时一次性迁移完整商家资料、保留禁用状态、候选和接收游标。
@Create OpenCode 2026-12-13
@Param t *testing.T 测试上下文
*/
func TestDealsLegacyRegistryMigration(t *testing.T) {
	db := openDealsTestDB(t)
	legacy := `{"merchants":[{"id":"stable","name":"Shop","hosts":["shop.test","billing.shop.test"],"aliases":["Alias"],"forum_accounts":{"let":["Official"]},"product_params":["product"],"public_params":["term"],"affiliate":{"parameter":"aff","value":"ours","product_param":"product","example_product":"https://shop.test/p?product=3","example_result":"https://shop.test/p?product=3&aff=ours"}}],"sources":[{"id":"news","kind":"email","name":"Shop","merchant":"stable","senders":["news@shop.test"]}]}`
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	_, err := service.Open(db, service.Settings{}, "", "", nil)
	must(err)
	must(db.Create(&model.Vendor{ID: "stable", Name: "Shop", Host: "shop.test", Manual: true, Disabled: true}).Error)
	must(db.Create(&model.SourceRegistry{ID: 1, Content: legacy, ReasoningEffort: "high"}).Error)
	must(db.Create(&model.SourceProgress{SourceID: "news", Cursor: "unread"}).Error)
	must(db.Create(&model.Candidate{Key: "one", SourceID: "news", Hash: "before"}).Error)
	for range 2 {
		_, err = service.Open(db, service.Settings{}, "", "", nil)
		must(err)
		var row model.SourceRegistry
		must(db.First(&row).Error)
		if !row.VendorsMigrated || row.ReasoningEffort != "high" || strings.Contains(row.Content, `"merchant`) || !strings.Contains(row.Content, `"official_host":"shop.test"`) {
			t.Fatalf("bad migration: %+v", row)
		}
		var v model.Vendor
		must(db.First(&v).Error)
		if v.ID != "stable" || !v.Disabled || !v.Manual || len(v.Hosts) != 1 || len(v.Aliases) != 1 || len(v.ForumAccounts["let"]) != 1 || v.Affiliate == nil || len(v.ProductParams) != 1 || len(v.PublicParams) != 1 || len(v.Sources) != 1 {
			t.Fatalf("incomplete profile: %+v", v)
		}
		var state model.SourceProgress
		must(db.First(&state).Error)
		var candidate model.Candidate
		must(db.First(&candidate).Error)
		if state.Cursor != "unread" || candidate.Hash != "before" {
			t.Fatal("migration reset incremental state")
		}
	}
}

/*
TestDealsTelegramImageRefresh
@Description 验证缓存续期、临时失败回退和不换 URL 的海报更新。
@Create OpenCode 2026-12-12 20:11:26
@Param t *testing.T 测试上下文
*/
func TestDealsTelegramImageRefresh(t *testing.T) {
	t.Setenv("DEALS_UPDATE_INTERVAL", "30m")
	settings, err := service.ParseSettings([]byte(`{"merchants":[{"id":"shop","name":"Shop","hosts":["shop.test"]}],"sources":[{"id":"channel","kind":"telegram","url":"https://t.me/s/shop","merchant":"shop","name":"Shop","interval":"1m","item_selector":"article[data-post]","content_selector":".poster"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	var downloads int
	client := &http.Client{Transport: dealsTransport(func(r *http.Request) (*http.Response, error) {
		var body bytes.Buffer
		status := 200
		if r.URL.Host == "t.me" {
			body.WriteString(`<article data-post="shop/1"><div class="poster"><img src="https://shop.test/poster.png"></div></article>`)
		} else {
			downloads++
			if downloads == 3 {
				status = 503
			}
			side := 64
			if downloads > 3 {
				side = 80
			}
			if err := png.Encode(&body, image.NewRGBA(image.Rect(0, 0, side, side))); err != nil {
				return nil, err
			}
		}
		return &http.Response{StatusCode: status, Request: r, Body: io.NopCloser(&body)}, nil
	})}
	db := openDealsTestDB(t)
	p, err := service.Open(db, settings, "", "", client)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now().UTC()
	var first model.Candidate
	for _, m := range []int{0, 1, 30, 31, 60, 61} {
		p.Collect(context.Background(), start.Add(time.Duration(m)*time.Minute))
		var c model.Candidate
		if err := db.First(&c).Error; err != nil {
			t.Fatal(err)
		}
		if m == 0 {
			first = c
		}
		if m < 61 && (c.Hash != first.Hash || !c.CollectedAt.Equal(start)) {
			t.Fatalf("unexpected content change at %dm", m)
		}
		if m == 61 && (c.Hash == first.Hash || c.PreviewHash != first.PreviewHash) {
			t.Fatal("same-URL poster replacement missed")
		}
	}
	if downloads != 4 {
		t.Fatalf("expected initial, refresh, failure and retry; got %d", downloads)
	}
}
