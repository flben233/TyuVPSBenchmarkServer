// Package test 验证后端模块行为及其集成边界。
package test

import (
	"context"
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

func htmlClient(body string) *http.Client {
	return &http.Client{Transport: dealsTransport(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Request: req, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
}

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
TestDealsRackNerdDiscoverySelector
@Description 只提交一个官网入口，传递定位套餐卡片的选择器。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param t *testing.T 测试上下文
@Modify description 显式载入示例工作流。
*/
func TestDealsRackNerdDiscoverySelector(t *testing.T) {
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

	api := taskServer(t, func(b testBatch, item testItem) (any, []model.Document) {
		if b.Type != "discover" || b.Selector != "article.sn-plan" || len(item.URLs) != 1 || item.URLs[0] != source.URL {
			t.Error("missing page selector or entry URL")
		}
		return []map[string]any{{"merchant": "RackNerd", "plan": "KVM", "price": "21.99", "currency": "USD", "billing_months": 12, "evidence_url": source.URL, "quote": "$21.99/year"}}, nil
	})
	defer api.Close()
	db := openDealsTestDB(t)
	client := htmlClient(`<div id="plans"><article class="sn-plan">KVM $21.99/year</article></div>`)
	pipeline, err := service.Open(db, registry, api.URL, "internal", client)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	now := time.Now().UTC()
	pipeline.Collect(ctx, now)
	if err := pipeline.Publish(ctx, now); err != nil {
		t.Fatal(err)
	}
	syncTasks(t, pipeline)
	var task model.AgentTask
	if err := db.First(&task).Error; err != nil || task.State != "partial" || task.Items[0].Status != "retry" {
		t.Fatalf("discovery without MCP evidence must retry: %v", err)
	}
	var progress model.SourceProgress
	if err := db.First(&progress).Error; err != nil || progress.LastSuccess == nil || progress.Failures != 0 {
		t.Fatalf("page fetch health should remain successful: %+v %v", progress, err)
	}
	var candidate model.Candidate
	if err := db.First(&candidate, "source_id = ?", source.ID).Error; err != nil || candidate.Hash == candidate.ProcessedHash || candidate.RetryFailures == 0 {
		t.Fatalf("failed discovery should keep the candidate retrying: %+v %v", candidate, err)
	}
}

/*
TestDealsForumSharedTopic
@Description 验证跨订阅重复和内容修改仍沿用首次入池的快照和进度。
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
	if err := db.Model(&first).Update("retry_after", retry).Error; err != nil {
		t.Fatal(err)
	}
	active = "/community"
	same := collect(now.Add(6 * time.Minute))
	if same.SourceID != first.SourceID || same.Hash != first.Hash || !same.RetryAfter.Equal(retry) {
		t.Fatal("an overlapping feed changed ownership or reset retry progress")
	}
	if err := db.Model(&first).Update("processed_hash", first.Hash).Error; err != nil {
		t.Fatal(err)
	}
	if done := collect(now.Add(12 * time.Minute)); done.Hash != done.ProcessedHash || !done.CollectedAt.Equal(first.CollectedAt) {
		t.Fatal("an unchanged post was requeued")
	}
	price = "15"
	if changed := collect(now.Add(18 * time.Minute)); changed.Hash != first.Hash || !changed.RetryAfter.Equal(retry) || changed.ProcessedHash != first.Hash {
		t.Fatal("an edited RSS post must not be collected again")
	}
}

/*
TestDealsRSSOnce
@Description 只读订阅，不按正文关键词预筛或请求详情。同一 GUID 修改 URL，或 URL 相同但 GUID 变化均不重复入池。
@Create OpenCode 2026-12-15
@Param t *testing.T 测试上下文
*/
func TestDealsRSSOnce(t *testing.T) {
	db := openDealsTestDB(t)
	source := service.Source{ID: "news", Name: "News", Kind: "rss", URL: "https://news.test/feed", Forum: "news", ContentSelector: ".legacy"}
	feed := `<rss><channel><item><guid>a</guid><title>Bonjour</title><link>https://news.test/thread/123#reply</link></item></channel></rss>`
	client := &http.Client{Transport: dealsTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/feed" || !strings.HasPrefix(r.UserAgent(), "Mozilla/5.0 ") {
			t.Errorf("unexpected request: %s", r.URL)
		}
		return &http.Response{Request: r, StatusCode: 200, Body: io.NopCloser(strings.NewReader(feed))}, nil
	})}
	now := time.Now().UTC()
	for n := range 4 {
		p, err := service.Open(db, service.Settings{Sources: []service.Source{source}}, "", "", client)
		if err != nil {
			t.Fatal(err)
		}
		p.Collect(context.Background(), now.Add(time.Duration(n)*time.Hour))
		var rows []model.Candidate
		if err = db.Find(&rows).Error; err != nil || len(rows) != 1 || rows[0].Title != "Bonjour" {
			t.Fatalf("RSS: %+v %v", rows, err)
		}
		if n == 0 {
			feed = strings.ReplaceAll(strings.ReplaceAll(feed, "Bonjour", "Changed"), "thread/123", "thread/124")
		} else if n == 1 {
			// 模拟旧版按论坛主题键保存的记录，此时只能靠原帖 URL 补关联。
			if err = db.Model(&rows[0]).Updates(map[string]any{"key": "legacy", "feed_url": nil, "processed_hash": rows[0].Hash}).Error; err != nil {
				t.Fatal(err)
			}
			feed = strings.ReplaceAll(strings.ReplaceAll(feed, "thread/124#reply", "thread/123"), ">a<", ">b<")
		} else if n == 2 {
			source.Workflow = "New instructions"
			feed = `<feed><entry><id>atom:3</id><title>Changed again</title><link href="https://news.test/thread/123"/></entry></feed>`
		}
	}
}

/*
TestDealsRSSCategories
@Description RSS 和 Atom 按条目级分类白名单过滤，未配置白名单的来源保持原有行为。
@Create OpenCode 2026-12-22
@Param t *testing.T 测试上下文
*/
func TestDealsRSSCategories(t *testing.T) {
	db := openDealsTestDB(t)
	rss := `<rss><channel><category>promotion</category>
<item><guid>keep</guid><title>RSS Keep</title><link>https://news.test/thread/1</link><category>promotion</category></item>
<item><guid>drop</guid><title>RSS Drop</title><link>https://news.test/thread/2</link><category>daily</category></item>
<item><guid>none</guid><title>RSS None</title><link>https://news.test/thread/3</link></item>
<item><guid>case</guid><title>RSS Case</title><link>https://news.test/thread/4</link><category>  Promotion  </category></item>
</channel></rss>`
	atom := `<feed>
<entry><id>keep</id><title>Atom Keep</title><link href="https://atom.test/thread/1"/><category term="promotion"/></entry>
<entry><id>drop</id><title>Atom Drop</title><link href="https://atom.test/thread/2"/><category term="tech"/></entry>
</feed>`
	all := `<rss><channel>
<item><guid>a</guid><title>All A</title><link>https://all.test/thread/1</link></item>
<item><guid>b</guid><title>All B</title><link>https://all.test/thread/2</link><category>daily</category></item>
</channel></rss>`
	client := &http.Client{Transport: dealsTransport(func(r *http.Request) (*http.Response, error) {
		body := map[string]string{"news.test": rss, "atom.test": atom, "all.test": all}[r.URL.Hostname()]
		return &http.Response{Request: r, StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	cfg := service.Settings{Sources: []service.Source{
		{ID: "news", Name: "News", Kind: "rss", URL: "https://news.test/feed", Forum: "news", Categories: []string{"promotion"}},
		{ID: "atom", Name: "Atom", Kind: "rss", URL: "https://atom.test/feed", Categories: []string{"promotion"}},
		{ID: "all", Name: "All", Kind: "rss", URL: "https://all.test/feed", Forum: "all"},
	}}
	p, err := service.Open(db, cfg, "", "", client)
	if err != nil {
		t.Fatal(err)
	}
	p.Collect(context.Background(), time.Now().UTC())
	var rows []model.Candidate
	if err = db.Order("title").Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	want := []string{"All A", "All B", "Atom Keep", "RSS Case", "RSS Keep"}
	if len(rows) != len(want) {
		t.Fatalf("filtered candidates: %+v", rows)
	}
	for i, title := range want {
		if rows[i].Title != title {
			t.Fatalf("candidate %d = %q, want %q", i, rows[i].Title, title)
		}
	}
}

/*
TestDealsPageChangeDetection
@Description 官网先由 Go 抓取比较内容指纹，未变化和抓取失败时不调用模型，内容变化后再交给 Agent。
@Create OpenCode 2026-12-21
@Param t *testing.T 测试上下文
*/
func TestDealsPageChangeDetection(t *testing.T) {
	t.Setenv("DEALS_UPDATE_INTERVAL", "1m")
	ctx, db, now := context.Background(), openDealsTestDB(t), time.Now().UTC()
	const sale = "https://shop.test/sale"
	page := `<html><body><div id="banner">Banner A</div><main id="plans"><article class="card">KVM $10 / year</article><script>var rev = 1;</script></main><footer>Footer A</footer></body></html>`
	fail := false
	client := &http.Client{Transport: dealsTransport(func(req *http.Request) (*http.Response, error) {
		code := http.StatusOK
		if fail {
			code = http.StatusServiceUnavailable
		}
		return &http.Response{StatusCode: code, Request: req, Body: io.NopCloser(strings.NewReader(page))}, nil
	})}
	price := "10"
	calls := 0
	api := taskServer(t, func(b testBatch, item testItem) (any, []model.Document) {
		calls++
		if b.Type != "discover" || b.Selector != ".card" || len(item.URLs) != 1 || item.URLs[0] != sale {
			t.Errorf("unexpected page discovery: %+v", b)
		}
		quote := "KVM $" + price + " / year"
		return []map[string]any{{"merchant": "Shop", "campaign": "Sale", "plan": "KVM", "price": price, "currency": "USD", "billing_months": 12, "quote": quote, "evidence_url": sale}}, []model.Document{{URL: sale, Text: quote}}
	})
	defer api.Close()
	cfg := service.Settings{
		Merchants: []service.Merchant{{ID: "shop", Name: "Shop", Hosts: []string{"shop.test"}}},
		Sources:   []service.Source{{ID: "sale", Kind: "page", Name: "Shop", URL: sale, Merchant: "shop", ContentSelector: "#plans", ItemSelector: ".card", Interval: "1m", Workflow: "extract plans"}},
	}
	p, err := service.Open(db, cfg, api.URL, "internal", client)
	if err != nil {
		t.Fatal(err)
	}
	run := func(at time.Time) {
		t.Helper()
		p.Collect(ctx, at)
		if err := p.Publish(ctx, at); err != nil {
			t.Fatal(err)
		}
		syncTasks(t, p)
	}
	run(now)
	if calls != 1 {
		t.Fatalf("initial page should invoke agent once: calls=%d", calls)
	}
	var candidate model.Candidate
	if err := db.First(&candidate, "source_id = ?", "sale").Error; err != nil || candidate.ItemID != "discover" || candidate.Hash == "" || candidate.Hash != candidate.ProcessedHash {
		t.Fatalf("initial candidate not processed: %+v %v", candidate, err)
	}
	// 选择器外内容与脚本变化不应触发新的发现任务。
	page = strings.Replace(page, "Banner A", "Banner B", 1)
	page = strings.Replace(page, "var rev = 1;", "var rev = 2;", 1)
	page = strings.Replace(page, "Footer A", "Footer B", 1)
	run(now.Add(2 * time.Minute))
	if calls != 1 {
		t.Fatalf("unchanged selected content invoked agent: calls=%d", calls)
	}
	var progress model.SourceProgress
	if err := db.First(&progress, "source_id = ?", "sale").Error; err != nil || progress.LastSuccess == nil || progress.Failures != 0 {
		t.Fatalf("unchanged page should keep source healthy: %+v %v", progress, err)
	}
	// 选中区域出现新价格后才生成新版本并调用模型。
	price = "12"
	page = strings.Replace(page, "KVM $10 / year", "KVM $12 / year", 1)
	run(now.Add(4 * time.Minute))
	if calls != 2 {
		t.Fatalf("changed page should invoke agent once: calls=%d", calls)
	}
	deals, total, err := p.List(ctx, request.ListDealsRequest{Page: 1, PageSize: 10}, now.Add(4*time.Minute))
	if err != nil || total != 1 || deals[0].Options[0].Price != "12" {
		t.Fatalf("changed page result missing: %+v total=%d err=%v", deals, total, err)
	}
	var taskCount int64
	if err := db.Model(&model.AgentTask{}).Count(&taskCount).Error; err != nil || taskCount != 2 {
		t.Fatalf("expected two discovery tasks, got %d %v", taskCount, err)
	}
	if err := db.First(&candidate, "source_id = ?", "sale").Error; err != nil || candidate.Hash != candidate.ProcessedHash {
		t.Fatalf("changed page candidate not processed: %+v %v", candidate, err)
	}
	processedHash := candidate.Hash
	// 抓取失败不创建候选或调用模型，连续失败进入告警状态并保留上一版结果。
	fail = true
	for i := range 3 {
		p.Collect(ctx, now.Add(time.Duration(5+i)*time.Minute))
	}
	if calls != 2 {
		t.Fatalf("fetch failure invoked agent: calls=%d", calls)
	}
	if err := db.First(&progress, "source_id = ?", "sale").Error; err != nil || progress.Failures != 3 || !strings.Contains(progress.Problem, "连续采集失败") {
		t.Fatalf("fetch failures not recorded: %+v %v", progress, err)
	}
	if err := db.First(&candidate, "source_id = ?", "sale").Error; err != nil || candidate.Hash != processedHash || candidate.Hash != candidate.ProcessedHash {
		t.Fatalf("fetch failure changed candidate: %+v %v", candidate, err)
	}
	deals, total, err = p.List(ctx, request.ListDealsRequest{Page: 1, PageSize: 10}, now.Add(8*time.Minute))
	if err != nil || total != 1 || deals[0].Options[0].Price != "12" {
		t.Fatalf("fetch failure overwrote published campaign: %+v total=%d err=%v", deals, total, err)
	}
	// 恢复抓取且内容变化后继续处理，不因连续失败永久停更。
	fail = false
	price = "14"
	page = strings.Replace(page, "KVM $12 / year", "KVM $14 / year", 1)
	run(now.Add(10 * time.Minute))
	if calls != 3 {
		t.Fatalf("recovered page change did not invoke agent: calls=%d", calls)
	}
	deals, total, err = p.List(ctx, request.ListDealsRequest{Page: 1, PageSize: 10}, now.Add(10*time.Minute))
	if err != nil || total != 1 || deals[0].Options[0].Price != "14" {
		t.Fatalf("recovered page result missing: %+v total=%d err=%v", deals, total, err)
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
				URL: testAFF, Rule: "保留商品参数并替换 aff",
			},
		}},
		Sources: []service.Source{
			{ID: "forum", Name: "Forum", Kind: "rss", URL: "https://forum.test/feed", Forum: "testforum", Interval: "1m"},
			{ID: "website", Name: "Vendor", Kind: "page", URL: "https://billing.vendor.test/sale", Merchant: "vendor", Interval: "1m"},
			{ID: "telegram", Name: "Vendor Telegram", Kind: "telegram", URL: "https://t.me/s/vendor", Merchant: "vendor", Interval: "1m"},
		},
	}
	var updated, soldOut, sourceFails atomic.Bool
	var modelCalls atomic.Int32
	sourceClient := &http.Client{Transport: dealsTransport(func(req *http.Request) (*http.Response, error) {
		body := `<rss version="2.0"><channel><item><guid>42</guid><title>Two VPS specials</title>
<link>https://forum.test/discussion/42/sale</link>
<description><![CDATA[<p>Edge VPS $12.99 / year</p><p>Starter VPS $3 / month</p>
<a href="` + strings.ReplaceAll(testProduct, "&", "&amp;") + `">Buy Edge</a>]]></description></item></channel></rss>`
		switch req.URL.Hostname() {
		case "billing.vendor.test":
			text := "Edge VPS $12.99 / year"
			if updated.Load() {
				text = "Edge VPS $14.99 / year"
			}
			if soldOut.Load() {
				text = "Edge VPS Sold out"
			}
			body = "<main>" + text + "</main>"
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
	api := taskServer(t, func(b testBatch, item testItem) (any, []model.Document) {
		if b.Affiliates["vendor.test"].URL != testAFF || b.Affiliates["vendor.test"].Rule == "" {
			t.Error("missing affiliate instruction")
		}
		modelCalls.Add(1)
		doc := item.Document
		var pages []model.Document
		if b.Type == "discover" {
			text := "Edge VPS $12.99 / year"
			if updated.Load() {
				text = "Edge VPS $14.99 / year"
			}
			if soldOut.Load() {
				text = "Edge VPS Sold out"
			}
			doc = model.Document{URL: item.URLs[0], Text: text, Links: []string{testProduct}}
			pages = []model.Document{doc}
		}
		price := "12.99"
		if strings.Contains(doc.Text, "$14.99") {
			price = "14.99"
		}
		offers := []map[string]any{{
			"merchant": "Vendor", "plan": "Edge VPS", "price": price, "currency": "USD",
			"billing_months": 12, "coupon": "", "purchase_url": testProduct, "affiliate_url": testAFF,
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
		return offers, pages
	})
	defer api.Close()
	open := func(token string) *service.Pipeline {
		pipeline, err := service.Open(db, settings, api.URL, token, sourceClient)
		if err != nil {
			t.Fatal(err)
		}
		return pipeline
	}
	ctx := context.Background()
	pipeline := open("")
	before := time.Date(2026, 12, 9, 0, 50, 0, 0, time.UTC)
	morning := before.Add(10 * time.Minute)
	filter := request.ListDealsRequest{Page: 1, PageSize: 10}
	pipeline.Collect(ctx, before)
	if err := pipeline.Publish(ctx, before); err != nil {
		t.Fatal(err)
	}
	if err := pipeline.SyncTasks(ctx); err == nil || modelCalls.Load() != 0 {
		t.Fatal("unavailable agent must leave the task pending")
	}
	pipeline = open("test-internal")
	if err := pipeline.Publish(ctx, morning.Add(16*time.Minute)); err != nil {
		t.Fatal(err)
	}
	syncTasks(t, pipeline)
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
	if err := pipeline.Publish(ctx, morning.Add(18*time.Minute)); err != nil {
		t.Fatal(err)
	}
	syncTasks(t, pipeline)
	if modelCalls.Load() != calls {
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
	if err := pipeline.Publish(ctx, morning.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	syncTasks(t, pipeline)
	if modelCalls.Load() != calls+1 {
		t.Fatalf("the next price change should publish within the hour: calls=%d, err=%v", modelCalls.Load(), err)
	}
	nextMorning := morning.Add(24 * time.Hour)
	if err := pipeline.Publish(ctx, nextMorning); err != nil {
		t.Fatal(err)
	}
	syncTasks(t, pipeline)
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
	syncTasks(t, pipeline)
	if _, total, err := pipeline.List(ctx, filter, lastMorning); err != nil || total != 0 {
		t.Fatalf("exact product sold out without a new price: total=%d, err=%v", total, err)
	}
}

/*
TestDealsMerchantPage
@Description 按筛选后的首次发现时间排列商家和卡内活动，展开时复用同一筛选范围。
@Create OpenCode 2026-12-16
*/
func TestDealsMerchantPage(t *testing.T) {
	db := openDealsTestDB(t)
	ctx, now := context.Background(), time.Now().UTC()
	p, err := service.Open(db, service.Settings{}, "", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	add := func(merchant, key, source string, age time.Duration) {
		t.Helper()
		c := model.Campaign{Key: key, MerchantID: merchant, Merchant: "同名商家", Title: key, State: model.Active,
			FirstSeen: now.Add(-age), Confirmed: now, Changed: now.Add(age)}
		if err := db.Create(&c).Error; err != nil {
			t.Fatal(err)
		}
		o := model.Offer{Key: key, CampaignID: c.ID, MerchantID: merchant, Terms: model.OfferTerms{Plan: key}}
		if err := db.Create(&o).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&model.SourceEvidence{Key: key, DealID: o.ID, Kind: source, SeenAt: now}).Error; err != nil {
			t.Fatal(err)
		}
	}
	add("a", "old", "website", 5*time.Hour)
	add("b", "middle", "website", 3*time.Hour)
	add("a", "second", "website", time.Hour)
	add("a", "first", "website", time.Hour)
	add("b", "newest", "community", time.Minute)

	f := request.ListDealsRequest{Page: 1, PageSize: 1, GroupBy: "merchant"}
	items, total, err := p.List(ctx, f, now)
	if err != nil || total != 2 || len(items) != 2 || items[0].Title != "newest" || items[1].Title != "middle" {
		t.Fatalf("all: %+v total=%d err=%v", items, total, err)
	}
	f.Source = "website"
	items, total, err = p.List(ctx, f, now)
	if err != nil || total != 2 || len(items) != 2 || items[0].MerchantID != "a" || items[0].MerchantTotal != 3 ||
		items[0].Title != "first" || items[1].Title != "second" {
		t.Fatalf("preview: %+v total=%d err=%v", items, total, err)
	}
	f.Page = 2
	items, total, err = p.List(ctx, f, now)
	if err != nil || total != 2 || len(items) != 1 || items[0].Title != "middle" || items[0].MerchantTotal != 1 {
		t.Fatalf("page 2: %+v total=%d err=%v", items, total, err)
	}
	f.GroupBy, f.MerchantID, f.Page, f.PageSize = "", "a", 1, 10
	items, total, err = p.List(ctx, f, now)
	if err != nil || total != 3 || len(items) != 3 || items[0].Title != "first" || items[2].Title != "old" {
		t.Fatalf("expanded: %+v total=%d err=%v", items, total, err)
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
@Description 验证推广链接与商品直链独立存储，规则变化时不沿用旧链接。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param t *testing.T 测试上下文
@Modify description 从文档样例读取配置。
*/
func TestDealsExampleSourcesAndAffiliateFallback(t *testing.T) {
	settings, err := service.LoadSettings("../docs/deals/sources.example.json")
	if err != nil || len(settings.Sources) < 10 {
		t.Fatalf("invalid example sources: %d, %v", len(settings.Sources), err)
	}
	for _, raw := range []string{
		`{"sources":[],"merchants":[{"id":"s","name":"Shop","hosts":["shop.test"],"affiliate":{"url":"javascript:alert(1)","rule":"ref"}}]}`,
		`{"sources":[],"merchants":[{"id":"s","name":"Shop","hosts":["shop.test"],"affiliate":{"url":"https://shop.test/aff"}}]}`,
	} {
		if _, err := service.ParseSettings([]byte(raw)); err == nil {
			t.Fatalf("invalid AFF configuration accepted: %s", raw)
		}
	}
	// 模型返回的链接与原始推广入口不同，不能用入口直接替换商品。
	db, ctx, now := openDealsTestDB(t), context.Background(), time.Now().UTC()
	const sale = "https://www.vendor.test/sale"
	api := taskServer(t, func(b testBatch, i testItem) (any, []model.Document) {
		if b.Affiliates["vendor.test"].URL != "https://ref.vendor.test/start" {
			t.Error("missing merchant rule")
		}
		return []map[string]any{{"merchant": "Vendor", "plan": "Edge", "coupon": "VPS10", "purchase_url": testProduct, "affiliate_url": testAFF, "evidence_url": sale}}, []model.Document{{URL: sale, Text: "Edge VPS10"}}
	})
	defer api.Close()
	cfg := service.Settings{Sources: []service.Source{{ID: "sale", Name: "Vendor", Kind: "page", URL: sale}}}
	client := htmlClient(`<main>Edge VPS10</main>`)
	p, err := service.Open(db, cfg, api.URL, "internal", client)
	if err != nil {
		t.Fatal(err)
	}
	setRule := func(rule string) {
		t.Helper()
		if err := db.Model(&model.Vendor{}).Where("id=?", "auto:vendor.test").Update("affiliate", rule).Error; err != nil {
			t.Fatal(err)
		}
		p, err = service.Open(db, service.Settings{}, api.URL, "internal", client)
		if err != nil {
			t.Fatal(err)
		}
	}
	setRule(`{"url":"https://ref.vendor.test/start","rule":"换成站主的 aff，保留优惠码"}`)
	p.Collect(ctx, now)
	if err = p.Publish(ctx, now); err != nil {
		t.Fatal(err)
	}
	syncTasks(t, p)
	var o model.Offer
	if err := db.First(&o).Error; err != nil || o.Terms.PurchaseURL != testProduct || o.AffiliateURL != testAFF {
		t.Fatalf("lost product or affiliate link: %+v %v", o, err)
	}
	setRule(`{"url":"https://ref.vendor.test/start","rule":"切换到新版推广链接"}`)
	items, total, err := p.List(ctx, request.ListDealsRequest{Page: 1, PageSize: 10}, now)
	if err != nil || total != 1 || len(items) != 1 || items[0].Affiliate || items[0].PurchaseURL != testProduct {
		t.Fatalf("stale affiliate: %+v %v", items, err)
	}
}
