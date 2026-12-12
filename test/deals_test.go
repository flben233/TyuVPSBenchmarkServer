// Package test 验证后端模块行为及其集成边界。
package test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"VPSBenchmarkBackend/internal/common"
	_ "VPSBenchmarkBackend/internal/deals"
	"VPSBenchmarkBackend/internal/deals/model"
	"VPSBenchmarkBackend/internal/deals/request"
	"VPSBenchmarkBackend/internal/deals/service"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type dealsTransport func(*http.Request) (*http.Response, error)

/*
RoundTrip
@Description 将测试请求交给当前用例提供的模拟传输函数。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param request *http.Request 待回放的网络请求
@Return response *http.Response 测试或回放响应
@Return err error 失败原因，成功为 nil
*/
func (roundTrip dealsTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return roundTrip(request)
}

const (
	testProduct = "https://billing.vendor.test/cart.php?pid=42&promocode=VPS10&aff=old"
	testAFF     = "https://billing.vendor.test/cart.php?pid=42&promocode=VPS10&aff=ours"
)

/*
openDealsTestDB
@Description 创建单连接的临时 SQLite 库，并在用例结束后关闭连接。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param t *testing.T 测试上下文
@Return db *gorm.DB 临时数据库连接
*/
func openDealsTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "deals.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { sqlDB.Close() })
	return db
}

/*
TestDealsRackNerdCollectsPriceSection
@Description 验证只采集实际套餐卡片并保留价格和商品直链。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param t *testing.T 测试上下文
@Modify description 显式载入示例工作流。
*/
func TestDealsRackNerdCollectsPriceSection(t *testing.T) {
	registry, err := service.LoadSettings("../docs/deals/sources.example.json")
	if err != nil {
		t.Fatal(err)
	}
	var source service.Source
	for _, entry := range registry.Sources {
		if entry.ID == "racknerd-sale" {
			source = entry
			break
		}
	}
	registry.Sources = []service.Source{source}

	const page = `<section id="plans"><article class="sn-plan">
<h3>1 GB KVM VPS</h3><p><span>$</span>21.99<small>/year</small></p>
<a href="https://my.racknerd.com/cart.php?a=add&amp;pid=952">Order now</a>
</article></section><main class="ccp-main">Control panel preview</main>`
	sourceClient := &http.Client{Transport: dealsTransport(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(page)), Request: req}, nil
	})}
	db := openDealsTestDB(t)
	pipeline, err := service.Open(db, registry, "", "", sourceClient)
	if err != nil {
		t.Fatal(err)
	}
	pipeline.Collect(context.Background(), time.Now())
	var candidate model.Candidate
	if err := db.First(&candidate).Error; err != nil {
		t.Fatal(err)
	}
	text := candidate.Document.Text
	if !strings.Contains(text, "21.99") || !strings.Contains(text, "/year") || strings.Contains(text, "Control panel preview") {
		t.Fatalf("expected the actual price section, got %q", text)
	}
	if len(candidate.Document.Links) != 1 ||
		candidate.Document.Links[0] != "https://my.racknerd.com/cart.php?a=add&pid=952" {
		t.Fatalf("expected the product link, got %v", candidate.Document.Links)
	}
}

/*
TestDealsForumSharedTopic
@Description 验证同一首帖在不同工作流间切换时保留处理进度，正文变化后仍可重新提取。
@Create OpenCode 2026-12-13
@Param t *testing.T 测试上下文
*/
func TestDealsForumSharedTopic(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	db := openDealsTestDB(t)
	sources := []service.Source{
		{ID: "offers", Name: "Offers", Kind: "rss", Forum: "let", URL: "https://forum.test/offers", Workflow: "Extract offers"},
		{ID: "community", Name: "Community", Kind: "rss", Forum: "let", URL: "https://forum.test/community", Workflow: "Screen community posts"},
	}
	active, price := "/offers", "12"
	client := &http.Client{Transport: dealsTransport(func(req *http.Request) (*http.Response, error) {
		item := ""
		if req.URL.Path == active {
			item = `<item><title>Winter VPS</title><link>https://forum.test/discussion/22/sale</link><description>Sale $` + price + ` per year</description></item>`
		}
		return &http.Response{StatusCode: 200, Request: req, Body: io.NopCloser(strings.NewReader("<rss><channel>" + item + "</channel></rss>"))}, nil
	})}
	p, err := service.Open(db, service.Settings{Sources: sources}, "", "", client)
	if err != nil {
		t.Fatal(err)
	}
	collect := func(at time.Time) model.Candidate {
		p.Collect(ctx, at)
		var rows []model.Candidate
		if err := db.Find(&rows).Error; err != nil || len(rows) != 1 {
			t.Fatalf("expected one shared topic, got %d: %v", len(rows), err)
		}
		return rows[0]
	}
	first := collect(now)
	retry := now.Add(15 * time.Minute)
	if err := db.Model(&first).Updates(map[string]any{"retry_after": retry, "resume": []byte("checkpoint")}).Error; err != nil {
		t.Fatal(err)
	}
	active = "/community"
	same := collect(now.Add(6 * time.Minute))
	if same.SourceID != first.SourceID || same.Hash != first.Hash || !same.RetryAfter.Equal(retry) || string(same.Resume) != "checkpoint" {
		t.Fatal("an overlapping feed changed ownership or reset retry progress")
	}
	if err := db.Model(&first).Update("processed_hash", first.Hash).Error; err != nil {
		t.Fatal(err)
	}
	if done := collect(now.Add(12 * time.Minute)); done.Hash != done.ProcessedHash || !done.CollectedAt.Equal(first.CollectedAt) {
		t.Fatal("an unchanged post was requeued")
	}
	price = "15"
	if changed := collect(now.Add(18 * time.Minute)); changed.Hash == first.Hash || !changed.RetryAfter.IsZero() || len(changed.Resume) != 0 {
		t.Fatal("a real price change must invalidate the old progress")
	}
}

/*
TestDealsLETUsesFirstPostTime
@Description 验证回复时间不能使旧的 LET 首帖重新上架。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param t *testing.T 测试上下文
*/
func TestDealsLETUsesFirstPostTime(t *testing.T) {
	now := time.Date(2026, 12, 9, 1, 30, 0, 0, time.UTC)
	fresh := now.Add(-36 * time.Hour)
	bumped := now.Add(-45 * 24 * time.Hour)
	var lastReply atomic.Int64
	lastReply.Store(now.Unix())
	source := service.Source{
		ID: "let", Name: "LowEndTalk", Kind: "rss", Forum: "let",
		URL: "https://lowendtalk.com/categories/offers/feed.rss", ContentSelector: ".ItemDiscussion .Message",
	}
	sourceClient := &http.Client{Transport: dealsTransport(func(req *http.Request) (*http.Response, error) {
		replyTime := time.Unix(lastReply.Load(), 0).UTC()
		if ua := req.Header.Get("User-Agent"); !strings.HasPrefix(ua, "Mozilla/5.0 ") || !strings.Contains(ua, "Chrome/") {
			t.Errorf("expected a desktop browser user agent, got %q", ua)
		}
		var body string
		if req.URL.Path == "/categories/offers/feed.rss" {
			body = fmt.Sprintf(`<rss><channel>
<item><title>Bumped VPS special</title><link>https://lowendtalk.com/discussion/11/old</link><pubDate>%s</pubDate></item>
<item><title>Recent VPS special</title><link>https://lowendtalk.com/discussion/22/recent</link><pubDate>%s</pubDate></item>
</channel></rss>`, replyTime.Format(time.RFC1123Z), fresh.Format(time.RFC1123Z))
		} else {
			posted := fresh
			if req.URL.Path == "/discussion/11/old" {
				posted = bumped
			}
			body = fmt.Sprintf(`<div class="ItemDiscussion">
<span class="DateCreated"><time datetime="%s">Original post</time></span>
<div class="Message">VPS $12.99 / year until tomorrow</div></div>
<div class="Comment"><time datetime="%s">Last reply</time></div>`, posted.Format(time.RFC3339), replyTime.Format(time.RFC3339))
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})}
	var calls atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		var input struct {
			AsOf      time.Time `json:"as_of"`
			Documents []struct {
				URL         string    `json:"url"`
				PublishedAt time.Time `json:"published_at"`
			} `json:"documents"`
		}
		if err := json.NewDecoder(req.Body).Decode(&input); err != nil || len(input.Documents) != 1 {
			t.Errorf("unexpected model input: %+v, %v", input, err)
		} else if doc := input.Documents[0]; doc.URL != "https://lowendtalk.com/discussion/22/recent" ||
			!doc.PublishedAt.Equal(fresh) || !input.AsOf.Equal(now) {
			t.Errorf("expected the new thread with its first-post time and the batch time: %+v", input)
		}
		_, _ = w.Write([]byte(`{"offers":[{"merchant":"Vendor","plan":"VPS","price":"12.99","currency":"USD","billing_months":12,"availability":"expired","evidence_url":"https://lowendtalk.com/discussion/22/recent","quote":"VPS $12.99 / year until tomorrow"}]}`))
	}))
	defer model.Close()
	pipeline, err := service.Open(openDealsTestDB(t), service.Settings{Sources: []service.Source{source}}, model.URL, "test-internal", sourceClient)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	pipeline.Collect(ctx, now)
	if err := pipeline.Publish(ctx, now); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatalf("only the new thread should reach the model, got %d calls", calls.Load())
	}
	if _, total, err := pipeline.List(ctx, request.ListDealsRequest{Page: 1, PageSize: 10}, now); err != nil || total != 0 {
		t.Fatalf("an expired community offer must not publish: total=%d, err=%v", total, err)
	}
	tomorrow := now.Add(24 * time.Hour)
	lastReply.Store(tomorrow.Unix())
	pipeline.Collect(ctx, tomorrow)
	if err := pipeline.Publish(ctx, tomorrow); err != nil || calls.Load() != 1 {
		t.Fatalf("a newer reply must not reprocess the original post: calls=%d, err=%v", calls.Load(), err)
	}
}

/*
TestDealsPipeline
@Description 验证采集到发布的完整路径及来源异常时的行为。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param t *testing.T 测试上下文
*/
func TestDealsPipeline(t *testing.T) {
	db := openDealsTestDB(t)

	settings := service.Settings{
		Merchants: []service.Merchant{{
			ID: "vendor", Name: "Vendor", Hosts: []string{"billing.vendor.test"},
			Affiliate: &service.AffiliateRule{
				Parameter: "aff", Value: "ours", ProductParam: "pid", ProductPath: "/cart.php",
				ExampleProduct: testProduct, ExampleResult: testAFF,
			},
		}},
		Sources: []service.Source{
			{ID: "forum", Name: "Forum", Kind: "rss", URL: "https://forum.test/feed", Forum: "testforum", Interval: "1m"},
			{ID: "website", Name: "Vendor", Kind: "page", URL: "https://billing.vendor.test/sale", Merchant: "vendor", Interval: "1m"},
			{ID: "telegram", Name: "Vendor Telegram", Kind: "telegram", URL: "https://t.me/s/vendor", Merchant: "vendor", Interval: "1m"},
		},
	}
	var updated, soldOut, sourceFails, modelReady atomic.Bool
	var modelCalls atomic.Int32
	sourceClient := &http.Client{Transport: dealsTransport(func(req *http.Request) (*http.Response, error) {
		body := `<rss version="2.0"><channel><item><guid>42</guid><title>Two VPS specials</title>
<link>https://forum.test/discussion/42/sale</link>
<description><![CDATA[<p>Edge VPS $12.99 / year</p><p>Starter VPS $3 / month</p>
<a href="` + strings.ReplaceAll(testProduct, "&", "&amp;") + `">Buy Edge</a>]]></description></item></channel></rss>`
		switch req.URL.Hostname() {
		case "billing.vendor.test":
			price := "12.99"
			if updated.Load() {
				price = "14.99"
			}
			headline := "Edge VPS $" + price + " / year"
			if soldOut.Load() {
				headline = "Edge VPS Sold out"
			}
			body = `<main><p>` + headline + `</p>
<a href="` + strings.ReplaceAll(testProduct, "&", "&amp;") + `">Buy Edge</a></main>`
		case "t.me":
			body = `<div class="tgme_widget_message" data-post="vendor/41">
<time datetime="2026-12-08T12:00:00Z"></time>
<div class="tgme_widget_message_text">Edge VPS $12.99 / year
<a href="` + strings.ReplaceAll(testProduct, "&", "&amp;") + `">Buy Edge</a></div></div>`
		}
		code := http.StatusOK
		if sourceFails.Load() {
			code = http.StatusServiceUnavailable
		}
		return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})}
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		modelCalls.Add(1)
		if r.URL.Path != "/internal/deals/extract" || r.Header.Get("Authorization") != "Bearer test-internal" {
			t.Errorf("unexpected model request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if !modelReady.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		var input struct {
			Documents []model.Document `json:"documents"`
		}
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil || len(input.Documents) == 0 {
			t.Errorf("invalid extraction request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		doc := input.Documents[0]
		price := "12.99"
		if strings.Contains(doc.Text, "$14.99") {
			price = "14.99"
		}
		offers := []map[string]any{{
			"merchant": "Vendor", "plan": "Edge VPS", "price": price, "currency": "USD",
			"billing_months": 12, "coupon": "", "purchase_url": testProduct,
			"evidence_url": doc.URL, "quote": "Edge VPS $" + price + " / year",
		}}
		if strings.Contains(doc.Text, "Sold out") {
			offers[0] = map[string]any{
				"merchant": "Vendor", "plan": "Edge VPS", "purchase_url": testProduct,
				"evidence_url": doc.URL, "quote": "Edge VPS Sold out", "availability": "sold_out",
			}
		}
		if strings.Contains(doc.Text, "Starter VPS") {
			offers = append(offers, map[string]any{
				"merchant": "Unlisted", "plan": "Starter VPS", "price": "3", "currency": "USD",
				"billing_months": 1, "evidence_url": doc.URL, "quote": "Starter VPS $3 / month",
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"offers": offers})
	}))
	defer model.Close()
	open := func() *service.Pipeline {
		pipeline, err := service.Open(db, settings, model.URL, "test-internal", sourceClient)
		if err != nil {
			t.Fatal(err)
		}
		return pipeline
	}
	ctx := context.Background()
	pipeline := open()
	before := time.Date(2026, 12, 9, 0, 50, 0, 0, time.UTC)
	morning := before.Add(10 * time.Minute)
	filter := request.ListDealsRequest{Page: 1, PageSize: 10}
	pipeline.Collect(ctx, before)
	if err := pipeline.Publish(ctx, before); err == nil || modelCalls.Load() != 1 {
		t.Fatalf("unavailable model should defer the item: calls=%d, err=%v", modelCalls.Load(), err)
	}

	modelReady.Store(true)
	pipeline = open() // Reload the batch and pending candidates from SQLite.
	if err := pipeline.Publish(ctx, morning.Add(16*time.Minute)); err != nil {
		t.Fatal(err)
	}
	offers, total, err := pipeline.List(ctx, filter, morning)
	if err != nil || total != 2 || len(offers) != 2 {
		t.Fatalf("want two distinct offers after retry, got %+v, %d, %v", offers, total, err)
	}
	annual := 12
	filter.BillingMonths = &annual
	filter.Source = "community"
	offers, total, err = pipeline.List(ctx, filter, morning)
	if err != nil || total != 1 || len(offers) != 1 {
		t.Fatalf("filter should find the merged annual offer: %+v, %d, %v", offers, total, err)
	}
	offer := offers[0]
	if offer.Price != "12.99" || offer.Verification != "verified" || len(offer.Sources) != 3 ||
		!offer.Affiliate || !strings.Contains(offer.PurchaseURL, "aff=ours") || !strings.Contains(offer.PurchaseURL, "promocode=VPS10") {
		t.Fatalf("merged offer or affiliate URL incorrect: %+v", offer)
	}
	calls := modelCalls.Load()
	pipeline.Collect(ctx, morning.Add(18*time.Minute))
	if err := pipeline.Publish(ctx, morning.Add(18*time.Minute)); err != nil || modelCalls.Load() != calls {
		t.Fatalf("unchanged sources should not invoke the model again: calls=%d, err=%v", modelCalls.Load(), err)
	}

	sourceFails.Store(true)
	pipeline.Collect(ctx, morning.Add(20*time.Minute))
	if _, total, err := pipeline.List(ctx, filter, morning); err != nil || total != 1 {
		t.Fatalf("failed sources should preserve the listing: total=%d, err=%v", total, err)
	}
	sourceFails.Store(false)
	updated.Store(true)
	pipeline.Collect(ctx, morning.Add(time.Hour))
	if err := pipeline.Publish(ctx, morning.Add(time.Hour)); err != nil || modelCalls.Load() != calls+1 {
		t.Fatalf("the next price change should publish within the hour: calls=%d, err=%v", modelCalls.Load(), err)
	}
	nextMorning := morning.Add(24 * time.Hour)
	if err := pipeline.Publish(ctx, nextMorning); err != nil {
		t.Fatal(err)
	}
	offers, total, err = pipeline.List(ctx, filter, nextMorning)
	if err != nil || total != 1 || len(offers) != 1 || offers[0].ID != offer.ID || offers[0].Price != "14.99" {
		t.Fatalf("new price should update the existing offer: %+v, %d, %v", offers, total, err)
	}
	soldOut.Store(true)
	pipeline.Collect(ctx, nextMorning.Add(time.Hour))
	lastMorning := nextMorning.Add(24 * time.Hour)
	if err := pipeline.Publish(ctx, lastMorning); err != nil {
		t.Fatal(err)
	}
	if _, total, err := pipeline.List(ctx, filter, lastMorning); err != nil || total != 0 {
		t.Fatalf("exact product sold out without a new price: total=%d, err=%v", total, err)
	}
}

/*
TestDealsPublicList
@Description 验证公开活动分页和管理接口的未登录限制。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param t *testing.T 测试上下文
@Modify description 覆盖来源清单接口的未登录请求。
*/
func TestDealsPublicList(t *testing.T) {
	t.Setenv("DEALS_ENABLED", "0")
	if err := common.InitDB(filepath.Join(t.TempDir(), "public-deals.db")); err != nil {
		t.Fatal(err)
	}
	db, err := common.GetDB().DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	router := gin.New()
	common.InitRouter("/api", router)
	for _, method := range []string{"GET", "POST"} {
		for _, path := range []string{"/api/admin/deals", "/api/admin/deals/sources"} {
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("%s %s without credentials: %d", method, path, rec.Code)
			}
		}
	}
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/deals?billing_months=0", nil))
	if response.Code != 200 || !strings.Contains(response.Body.String(), `"data":[]`) {
		t.Fatalf("expected an empty paginated response: %s", response.Body.String())
	}
	response = httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/deals?page_size=51", nil))
	if response.Code != 400 {
		t.Fatalf("page size must be bounded: %d", response.Code)
	}
}

/*
TestDealsExampleSourcesAndAffiliateFallback
@Description 验证示例清单和推广链接替换失败时的原链接回退。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param t *testing.T 测试上下文
@Modify description 从文档样例读取配置。
*/
func TestDealsExampleSourcesAndAffiliateFallback(t *testing.T) {
	settings, err := service.LoadSettings("../docs/deals/sources.example.json")
	if err != nil || len(settings.Sources) < 10 {
		t.Fatalf("invalid example sources: %d, %v", len(settings.Sources), err)
	}
	merchant := service.Merchant{
		Hosts: []string{"billing.vendor.test"},
		Affiliate: &service.AffiliateRule{
			ProductPath: "/cart.php", ProductParam: "pid", Parameter: "aff", Value: "ours",
			WrapperURL: "https://ref.vendor.test/go", TargetParameter: "target",
		},
	}
	wrapped, applied := merchant.PurchaseLink(testProduct)
	if !applied || !strings.Contains(wrapped, "aff=ours") ||
		!strings.Contains(wrapped, "pid%3D42%26promocode%3DVPS10") || strings.Contains(wrapped, "old") {
		t.Fatalf("wrapper must retain the product and promocode: %s", wrapped)
	}
	for _, original := range []string{"https://other.test/cart.php?pid=42", "https://billing.vendor.test/cart.php"} {
		if result, applied := merchant.PurchaseLink(original); applied || result != original {
			t.Fatalf("unexpected substitution for %q: %s", original, result)
		}
	}
}
