package test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"VPSBenchmarkBackend/internal/deals/model"
	"VPSBenchmarkBackend/internal/deals/request"
	"VPSBenchmarkBackend/internal/deals/service"
	"VPSBenchmarkBackend/internal/deals/store"
)

/*
TestDealsExampleWorkflowsReplay
@Description 验证示例清单的全部来源可离线采集、按卡片拆分并跨订阅去重。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param t *testing.T 测试上下文
@Modify description 验证同一页面的不同商品编号分别生成候选。
*/
func TestDealsExampleWorkflowsReplay(t *testing.T) {
	settings, err := service.LoadSettings("../docs/deals/sources.example.json")
	if err != nil {
		t.Fatal(err)
	}
	fixtures := map[string]string{}
	for _, name := range []string{"sources", "dmit-news"} {
		data, err := os.ReadFile("../docs/deals/fixtures/" + name + ".json")
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, &fixtures); err != nil {
			t.Fatal(err)
		}
	}
	client := &http.Client{Transport: dealsTransport(func(req *http.Request) (*http.Response, error) {
		body, ok := fixtures[req.URL.String()]
		if !ok {
			t.Errorf("unexpected fetch %s", req.URL)
		}
		return &http.Response{StatusCode: 200, Request: req, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	db := openDealsTestDB(t)
	p, err := service.Open(db, settings, "", "", client)
	if err != nil {
		t.Fatal(err)
	}
	p.Collect(context.Background(), time.Now().UTC())
	var rows []model.Candidate
	if err := db.Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	var sources []model.SourceProgress
	if err := db.Find(&sources).Error; err != nil {
		t.Fatal(err)
	}
	if len(sources) != len(settings.Sources) {
		t.Fatalf("only %d polls", len(sources))
	}
	for _, s := range sources {
		if s.Failures != 0 || s.LastSuccess == nil {
			t.Errorf("poll failed: %s", s.SourceID)
		}
	}
	// Two RackNerd and two GreenCloud options, two unique LET topics across three feed entries.
	if len(rows) != 13 {
		t.Fatalf("got %d candidates", len(rows))
	}
	for _, c := range rows {
		if strings.Contains(c.Document.Text, "unrelated plan") {
			t.Fatal("reply leaked into first post")
		}
		if c.SourceID == "dmit-news" && !strings.Contains(c.Document.Text, "Winter VPS Sale") {
			t.Fatal("did not reach the announcement")
		}
	}
}

/*
TestDealsCampaignLifecycle
@Description 验证活动归并、状态转换和价格历史在多轮复查中的一致性。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param t *testing.T 测试上下文
*/
func TestDealsCampaignLifecycle(t *testing.T) {
	t.Setenv("DEALS_UPDATE_INTERVAL", "2h")
	t.Setenv("DEALS_RECHECK_INTERVAL", "10m")
	t.Setenv("DEALS_HIDE_AFTER", "1h")
	db := openDealsTestDB(t)
	now := time.Date(2026, 12, 11, 23, 59, 0, 0, time.UTC)
	ctx := context.Background()
	url := "https://shop.example/sale"
	stock := "Tokyo $18 / year in stock"
	client := &http.Client{Transport: dealsTransport(func(req *http.Request) (*http.Response, error) {
		text := "<main>Winter VPS Sale " + stock + " Paris $16 / year in stock</main>"
		return &http.Response{StatusCode: 200, Request: req, Body: io.NopCloser(strings.NewReader(text))}, nil
	})}
	var tokyo uint
	var paris uint
	reviews := 0
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/deals/extract":
			fmt.Fprintf(w, `{"offers":[
    {"campaign":"Winter VPS Sale","merchant":"Shop","plan":"Tokyo","price":"18","currency":"USD","billing_months":12,"evidence_url":%q,"quote":"Tokyo $18 / year in stock"},
    {"campaign":"Winter VPS Sale","merchant":"Shop","plan":"Paris","price":"16","currency":"USD","billing_months":12,"evidence_url":%q,"quote":"Paris $16 / year in stock"}]}`, url, url)
		case "/internal/deals/review":
			reviews++
			verdict := "valid"
			status := "available"
			price := "20"
			if strings.Contains(stock, "sold out") {
				status = "sold_out"
				price = ""
			}
			if strings.Contains(stock, "expired") {
				verdict = "invalid"
			}
			if stock == "missing" {
				fmt.Fprint(w, `{"verdict":"invalid","quote":"sale expired","url":"https://shop.example/sale"}`)
				return
			}
			fmt.Fprintf(w, `{"verdict":%q,"reason":"review","url":%q,"quote":%q,"options":[{"id":%d,"availability":%q,"price":%q,"quote":%q}]}`, verdict, url, stock, tokyo, status, price, stock)
		default:
			t.Errorf("unexpected model action %s", r.URL.Path)
		}
	}))
	defer api.Close()
	cfg := service.Settings{Merchants: []service.Merchant{{ID: "shop", Name: "Shop", Hosts: []string{"shop.example"}}}, Sources: []service.Source{{ID: "news", Kind: "page", URL: url, Merchant: "shop", Name: "Shop"}}}
	p, err := service.Open(db, cfg, api.URL, "internal", client)
	if err != nil {
		t.Fatal(err)
	}
	p.Collect(ctx, now)
	if err := p.Publish(ctx, now); err != nil {
		t.Fatal(err)
	}
	f := request.ListDealsRequest{Page: 1, PageSize: 10}
	deals, total, err := p.List(ctx, f, now)
	if err != nil || total != 1 || len(deals[0].Options) != 2 {
		t.Fatalf("campaign grouping: %+v %v", deals, err)
	}
	tokyo = deals[0].Options[0].ID
	paris = deals[0].Options[1].ID
	if tokyo == paris {
		t.Fatal("distinct options collapsed")
	}
	check := func(offset time.Duration, expected string) {
		t.Helper()
		if err := p.Recheck(ctx, now.Add(offset)); err != nil {
			t.Fatal(err)
		}
		var row model.Campaign
		if err := db.First(&row).Error; err != nil || row.State != expected {
			t.Fatalf("at %s want %s, got %+v (%v)", offset, expected, row, err)
		}
	}
	check(time.Minute, model.Active)
	if reviews != 0 {
		t.Fatalf("checked before due")
	}
	stock = "Tokyo sold out"
	check(10*time.Minute, model.Active)
	deals, total, err = p.List(ctx, f, now.Add(10*time.Minute))
	if err != nil || total != 1 || deals[0].Options[0].Availability != "sold_out" {
		t.Fatalf("partial stock %+v %v", deals, err)
	}
	stock = "missing"
	check(71*time.Minute, model.Hidden)
	stock = "Tokyo $20 / year in stock"
	check(82*time.Minute, model.Active)
	deals, total, err = p.List(ctx, f, now.Add(82*time.Minute))
	if err != nil || total != 1 || deals[0].Options[0].Price != "20" || len(deals[0].Options[0].History) != 2 {
		t.Fatalf("recovery %+v %v", deals, err)
	}
	stock = "Winter VPS Sale expired"
	check(93*time.Minute, model.Ended)
	check(48*time.Hour, model.Ended)
	if reviews != 4 {
		t.Fatalf("expected 4 reviews, got %d", reviews)
	}
}

/*
TestDealsImageMailRequiresPublicOffer
@Description 验证图片邮件可交给模型且只有公开优惠允许发布。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param t *testing.T 测试上下文
*/
func TestDealsImageMailRequiresPublicOffer(t *testing.T) {
	ctx := context.Background()
	db := openDealsTestDB(t)
	now := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	merchant := service.Merchant{ID: "shop", Name: "Shop", Hosts: []string{"shop.test"}}
	source := service.Source{Kind: "email", Merchant: "shop", Name: "Newsletter", ID: "news", Senders: []string{"sale@shop.test"}}
	var poster bytes.Buffer
	if err := png.Encode(&poster, image.NewRGBA(image.Rect(0, 0, 128, 64))); err != nil {
		t.Fatal(err)
	}
	raw := strings.ReplaceAll(`From: sale@shop.test
Date: Fri, 11 Dec 2026 20:00:00 +0000
Authentication-Results: mx.test; dmarc=pass header.from=shop.test
MIME-Version: 1.0
Content-Type: multipart/mixed; boundary="b"

--b
Content-Type: image/png
Content-Disposition: attachment; filename=deal.png
Content-Transfer-Encoding: base64

`+base64.StdEncoding.EncodeToString(poster.Bytes())+`
--b--
`, "\n", "\r\n")
	doc, ok := service.ParsePromotionMail([]byte(raw), source, merchant, "mx.test")
	if !ok || len(doc.Images) != 1 || !strings.HasPrefix(doc.Images[0], "data:image/png;base64,") {
		t.Fatal("lost image-only email")
	}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			Documents []model.Document `json:"documents"`
		}
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil || len(input.Documents) != 1 || len(input.Documents[0].Images) != 1 {
			t.Error("missing image evidence")
		}
		fmt.Fprintf(w, `{"offers":[
			{"campaign":"Winter","plan":"All VPS","coupon":"SAVE25","public_promotion":true,"image":1,"quote":"All customers 25%% off SAVE25","evidence_url":%q},
			{"campaign":"Private","plan":"VPS","coupon":"MY20","image":1,"quote":"20%% off MY20","evidence_url":%q},
			{"campaign":"Wrong code","plan":"VPS","coupon":"OTHER","public_promotion":true,"image":1,"quote":"25%% off SAVE25","evidence_url":%q}]}`, doc.URL, doc.URL, doc.URL)
	}))
	defer api.Close()
	p, err := service.Open(db, service.Settings{Sources: []service.Source{source}, Merchants: []service.Merchant{merchant}}, api.URL, "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&model.Candidate{Key: "mail", Hash: "1", SourceID: source.ID, Document: doc, PublishedAt: *doc.PublishedAt, CollectedAt: now}).Error; err != nil {
		t.Fatal(err)
	}
	if err := p.Publish(ctx, now); err != nil {
		t.Fatal(err)
	}
	items, total, err := p.List(ctx, request.ListDealsRequest{Source: "email", Page: 1, PageSize: 10}, now)
	if err != nil || total != 1 || items[0].Coupon != "SAVE25" || items[0].Verification != "unverified" || items[0].Sources[0].URL != "" || !items[0].Sources[0].SeenAt.Equal(*doc.PublishedAt) {
		t.Fatalf("unexpected email publication %+v %v", items, err)
	}
}

/*
TestDealsSameProductDifferentCampaigns
@Description 验证同一商品的不同促销活动保持独立。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param t *testing.T 测试上下文
*/
func TestDealsSameProductDifferentCampaigns(t *testing.T) {
	ctx := context.Background()
	db := openDealsTestDB(t)
	now := time.Now().UTC()
	url := "https://shop.test/specials"
	page := "Winter sale $20 / year"
	client := &http.Client{Transport: dealsTransport(func(req *http.Request) (*http.Response, error) {
		body := `<main>` + page + `<a href="/cart.php?pid=23">Buy</a></main>`
		return &http.Response{StatusCode: 200, Request: req, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/deals/review" {
			fmt.Fprintf(w, `{"verdict":"invalid","url":%q,"quote":"Spring sale expired"}`, url)
			return
		}
		fmt.Fprint(w, `{"offers":[`)
		for i, name := range []string{"Winter", "Spring"} {
			if !strings.Contains(page, name) {
				continue
			}
			if i > 0 {
				fmt.Fprint(w, ",")
			}
			fmt.Fprintf(w, `{"campaign":"%s sale","plan":"KVM","merchant":"Shop","price":"20","currency":"USD","billing_months":12,"purchase_url":"https://shop.test/cart.php?pid=23","evidence_url":%q,"quote":"%s sale $20 / year"}`, name, url, name)
		}
		fmt.Fprint(w, `]}`)
	}))
	defer api.Close()
	p, err := service.Open(db, service.Settings{Sources: []service.Source{{ID: "shop", Kind: "page", URL: url, Name: "Shop", Merchant: "shop"}}, Merchants: []service.Merchant{{ID: "shop", Name: "Shop", Hosts: []string{"shop.test"}}}}, api.URL, "test", client)
	if err != nil {
		t.Fatal(err)
	}
	publish := func(n int, want int64) {
		t.Helper()
		at := now.Add(time.Duration(n) * time.Hour)
		p.Collect(ctx, at)
		if err := p.Publish(ctx, at); err != nil {
			t.Fatal(err)
		}
		_, total, err := p.List(ctx, request.ListDealsRequest{Page: 1, PageSize: 10}, at)
		if err != nil || total != want {
			t.Fatalf("want %d activities, got %d: %v", want, total, err)
		}
	}
	publish(0, 1)
	page += " Spring sale $20 / year"
	publish(1, 2)
	page = "Winter sale $20 / year Spring sale expired"
	if err := p.Recheck(ctx, now.Add(8*time.Hour)); err != nil {
		t.Fatal(err)
	}
	var winter model.Campaign
	if err := db.Where("title = ?", "Winter sale").First(&winter).Error; err != nil || winter.State != model.Active {
		t.Fatal("another campaign's expiry affected Winter")
	}
	s, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Manage(ctx, 1, request.Manage{Action: "remove", ID: winter.ID}); err != nil {
		t.Fatal(err)
	}
	page = "Winter sale $20 / year Spring sale $20 / year repost"
	publish(9, 0)
}

/*
TestDealsCartRequiresMatchingTerms
@Description 验证匿名试券的商品、价格及适用条件必须一致。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param t *testing.T 测试上下文
*/
func TestDealsCartRequiresMatchingTerms(t *testing.T) {
	db := openDealsTestDB(t)
	ctx := context.Background()
	now := time.Now().UTC()
	const sale = "https://shop.test/promotion"
	const product = "https://shop.test/cart.php?a=add&pid=5&aff=other"
	t.Setenv("DEALS_RECHECK_INTERVAL", "1m")
	settings := service.Settings{Merchants: []service.Merchant{{ID: "shop", Name: "Shop", Hosts: []string{"shop.test"}}}, Sources: []service.Source{{ID: "sale", Name: "Shop", URL: sale, Merchant: "shop", Browser: true, Kind: "page"}}}
	client := &http.Client{Transport: dealsTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != sale {
			t.Errorf("ordinary fetch touched cart: %s", req.URL)
		}
		body := `<main>Winter VPS SAVE25 $15 / year <a href="` + product + `">Buy</a></main>`
		return &http.Response{StatusCode: 200, Request: req, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	text := "Login required. Coupon SAVE25 expired"
	verdict := "invalid"
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/deals/extract":
			fmt.Fprintf(w, `{"offers":[{"campaign":"Winter","merchant":"Shop","plan":"VPS","coupon":"SAVE25","price":"15","currency":"USD","billing_months":12,"quote":"Winter VPS SAVE25 $15 / year","evidence_url":%q,"purchase_url":%q}]}`, sale, product)
		case "/internal/deals/render":
			var input struct{ URL, Coupon string }
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil || input.URL != "https://shop.test/cart.php?a=add&billingcycle=annually&pid=5" || input.Coupon != "SAVE25" {
				t.Errorf("incorrect cart task: %+v, %v", input, err)
			}
			json.NewEncoder(w).Encode(model.Document{URL: input.URL, Text: text, BeforeCoupon: "VPS $20 / year", Links: []string{}})
		case "/internal/deals/review":
			var req struct{ Documents []model.Document }
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Documents) != 2 || req.Documents[1].BeforeCoupon == "" {
				t.Errorf("bad review %v", err)
				return
			}
			json.NewEncoder(w).Encode(store.Review{URL: req.Documents[1].URL, Quote: text, Verdict: verdict})
		default:
			t.Error(r.URL.Path)
		}
	}))
	defer api.Close()
	t.Setenv("DEALS_BROWSER_URL", api.URL)
	p, err := service.Open(db, settings, api.URL, "test", client)
	if err != nil {
		t.Fatal(err)
	}
	p.Collect(ctx, now)
	if err := p.Publish(ctx, now); err != nil {
		t.Fatal(err)
	}
	for i, step := range []struct{ message, verdict, state, method string }{
		{text, "invalid", model.Active, "website"},
		{"Coupon OTHER expired", "invalid", model.Active, "website"},
		{"Coupon SAVE25 not applied", "valid", model.Active, "website"},
		{"Coupon OTHER applied", "valid", model.Active, "website"},
		{"Coupon SAVE25 applied. VPS $15 / year", "valid", model.Active, "cart"},
		{"Coupon SAVE25 expired", "invalid", model.Ended, "cart"},
	} {
		text, verdict = step.message, step.verdict
		if err := p.Recheck(ctx, now.Add(time.Duration(i+1)*time.Minute)); err != nil {
			t.Fatal(err)
		}
		var c model.Campaign
		if err := db.First(&c).Error; err != nil || c.State != step.state || c.Method != step.method {
			t.Fatalf("after %q: %+v %v", text, c, err)
		}
	}
}

/*
TestDealsStopTrackingAndMerchantCleanup
@Description 验证停追边界和人工、动态商家的不同保留策略。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param t *testing.T 测试上下文
*/
func TestDealsStopTrackingAndMerchantCleanup(t *testing.T) {
	db := openDealsTestDB(t)
	s, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	now := time.Now().UTC()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, key := range []string{"auto", "permanent", "removed"} {
		must(db.Create(&model.Vendor{ID: key, Host: key + ".example"}).Error)
		must(db.Create(&model.Campaign{Key: key, MerchantID: key, Confirmed: now, State: model.Stock, TrackStock: true, NextCheck: now}).Error)
	}
	must(s.Manage(ctx, 42, request.Manage{Action: "promote", Key: "permanent"}))
	rows, err := s.Due(ctx, now)
	must(err)
	if len(rows) != 3 {
		t.Fatal("stock tracking must stay active")
	}
	stale := rows[2]
	must(s.Manage(ctx, 42, request.Manage{Action: "remove", ID: stale.ID}))
	must(s.Reviewed(ctx, stale, store.Review{Verdict: "valid"}, now.Add(time.Minute)))
	must(db.First(&stale, stale.ID).Error)
	if stale.State != model.Removed {
		t.Fatal("stale model response overrode admin removal")
	}
	rows, err = s.Due(ctx, now.Add(30*24*time.Hour))
	must(err)
	if len(rows) != 2 {
		t.Fatal("exactly 30 days should still be tracked")
	}
	rows, err = s.Due(ctx, now.Add(30*24*time.Hour+time.Second))
	must(err)
	if len(rows) != 0 {
		t.Fatal("over 30 days should stop")
	}
	var vendors []model.Vendor
	must(db.Find(&vendors).Error)
	if len(vendors) != 1 || vendors[0].ID != "permanent" {
		t.Fatalf("wrong cleanup %+v", vendors)
	}
}

/*
TestDealsPromotionMail
@Description 验证发件认证及公开促销正文的解析与过滤。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param t *testing.T 测试上下文
*/
func TestDealsPromotionMail(t *testing.T) {
	s := service.Source{Kind: "email", Senders: []string{"sales@vendor.test"}}
	m := service.Merchant{ID: "v", Hosts: []string{"vendor.test"}}
	raw := strings.ReplaceAll(`From: sales@vendor.test
To: personal@example.org
Date: Fri, 11 Dec 2026 18:00:00 +0000
Authentication-Results: mx.test; dmarc=pass header.from=vendor.test
Message-ID: <secret-id@vendor.test>
Subject: Winter sale
Content-Type: text/html; charset=utf-8

<p>Dear User</p><p>25% off with SAVE25</p><p>personal@example.org</p>
<a href="https://vendor.test/promo?utm_source=private-id">Sale</a>
<a href="https://vendor.test/unsubscribe?id=personal">Unsubscribe</a>`, "\n", "\r\n")
	doc, ok := service.ParsePromotionMail([]byte(raw), s, m, "mx.test")
	b, _ := json.Marshal(doc)
	if !ok || !strings.Contains(doc.Text, "SAVE25") || len(doc.Links) != 1 || doc.Links[0] != "https://vendor.test/promo" {
		t.Fatalf("mail not parsed: %s", b)
	}
	for _, bad := range []string{"personal", "private-id", "secret-id", "unsubscribe", "Dear User"} {
		if strings.Contains(strings.ToLower(string(b)), strings.ToLower(bad)) {
			t.Fatalf("private field %q leaked", bad)
		}
	}
	for _, bad := range []string{strings.Replace(raw, "dmarc=pass", "dmarc=fail", 1), strings.Replace(raw, "Winter sale", "Password reset login", 1)} {
		if _, ok := service.ParsePromotionMail([]byte(bad), s, m, "mx.test"); ok {
			t.Fatal("private or unauthenticated mail accepted")
		}
	}
}

/*
TestDealsRetryFromNewsCheckpoint
@Description 验证访问商品详情失败后可复用已完成的公告访问路径。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param t *testing.T 测试上下文
*/
func TestDealsRetryFromNewsCheckpoint(t *testing.T) {
	db := openDealsTestDB(t)
	now := time.Now().UTC()
	ctx := context.Background()
	const news = "https://shop.example/news"
	const details = "https://shop.example/offer"
	cfg := service.Settings{Merchants: []service.Merchant{{ID: "shop", Name: "Shop", Hosts: []string{"shop.example"}}}, Sources: []service.Source{{ID: "news", Kind: "page", URL: news, Merchant: "shop", Name: "Shop"}}}
	fetches := 0
	client := &http.Client{Transport: dealsTransport(func(req *http.Request) (*http.Response, error) {
		text := `<main>Winter sale <a href="/offer">Offer</a></main>`
		if req.URL.Path == "/offer" {
			fetches++
			text = `<main>Save 30% with SAVE30</main>`
		}
		return &http.Response{StatusCode: 200, Request: req, Body: io.NopCloser(strings.NewReader(text))}, nil
	})}
	calls := 0
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var req struct {
			Documents []model.Document `json:"documents"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		if len(req.Documents) == 1 {
			fmt.Fprintf(w, `{"offers":[],"verify_links":[%q,"https://other.example/ignored"]}`, details)
		} else if calls == 2 {
			w.WriteHeader(502)
		} else {
			fmt.Fprintf(w, `{"offers":[{"campaign":"Winter","merchant":"Shop","plan":"All","coupon":"SAVE30","quote":"Save 30%% with SAVE30","evidence_url":%q}]}`, details)
		}
	}))
	defer api.Close()
	open := func() *service.Pipeline {
		p, err := service.Open(db, cfg, api.URL, "internal", client)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	p := open()
	p.Collect(ctx, now)
	if err := p.Publish(ctx, now); err != nil {
		t.Fatal(err)
	}
	p = open()
	if err := p.Publish(ctx, now.Add(16*time.Minute)); err != nil {
		t.Fatal(err)
	}
	deals, n, err := p.List(ctx, request.ListDealsRequest{Page: 1, PageSize: 10}, now.Add(16*time.Minute))
	if err != nil || calls != 3 || fetches != 1 || n != 1 || deals[0].Coupon != "SAVE30" || deals[0].Price != "" {
		t.Fatalf("resume calls=%d fetches=%d deals=%+v err=%v", calls, fetches, deals, err)
	}
}

/*
TestDealsDiscoveredMerchantStockAndCoupon
@Description 验证自动登记商家的库存追踪与券码状态。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Param t *testing.T 测试上下文
*/
func TestDealsDiscoveredMerchantStockAndCoupon(t *testing.T) {
	ctx := context.Background()
	db := openDealsTestDB(t)
	t.Setenv("DEALS_RECHECK_INTERVAL", "5m")
	when := time.Now().UTC()
	const url = "https://new-vendor.example/winter"
	cfg := service.Settings{Sources: []service.Source{{ID: "forum", Name: "Forum", Forum: "forum", Kind: "rss", URL: "https://forum.example/feed"}}}
	page := "SAVE25 VPS sale sold out"
	client := &http.Client{Transport: dealsTransport(func(req *http.Request) (*http.Response, error) {
		body := "<main>" + page + "</main>"
		if req.URL.Hostname() == "forum.example" {
			body = `<rss><channel><item><title>VPS Winter</title><link>https://forum.example/post-42</link><description><![CDATA[<p>25% off with SAVE25</p><a href="` + url + `">NewVendor</a>]]></description></item></channel></rss>`
		}
		return &http.Response{StatusCode: 200, Request: req, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/deals/extract" {
			fmt.Fprintf(w, `{"offers":[{"campaign":"Winter","plan":"VPS","merchant":"NewVendor","coupon":"SAVE25","evidence_url":"https://forum.example/post-42","official_url":%q,"quote":"25%% off with SAVE25"}]}`, url)
			return
		}
		var req struct {
			Options []struct {
				ID uint `json:"id"`
			} `json:"options"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Options) != 1 {
			t.Errorf("bad review input")
			return
		}
		verdict := "sold_out"
		if strings.Contains(page, "in stock") {
			verdict = "valid"
		}
		if strings.Contains(page, "expired") {
			verdict = "invalid"
		}
		var options []map[string]any
		if verdict == "valid" {
			options = append(options, map[string]any{"id": req.Options[0].ID, "availability": "available", "quote": page})
		}
		json.NewEncoder(w).Encode(map[string]any{"verdict": verdict, "url": url, "quote": page, "options": options})
	}))
	defer api.Close()
	p, err := service.Open(db, cfg, api.URL, "internal", client)
	if err != nil {
		t.Fatal(err)
	}
	p.Collect(ctx, when)
	if err = p.Publish(ctx, when); err != nil {
		t.Fatal(err)
	}
	check := func(minutes int, state string, count int64) {
		t.Helper()
		now := when.Add(time.Duration(minutes) * time.Minute)
		if err := p.Recheck(ctx, now); err != nil {
			t.Fatal(err)
		}
		var c model.Campaign
		if err := db.First(&c).Error; err != nil || c.State != state {
			t.Fatalf("want %s, got %+v %v", state, c, err)
		}
		var registered int64
		if err := db.Model(&model.Vendor{}).Where("manual = false").Count(&registered).Error; err != nil || registered != count {
			t.Fatalf("registered %d want %d; %v", registered, count, err)
		}
	}
	check(0, model.Active, 1)
	check(6, model.Stock, 1)
	check(12, model.Stock, 1)
	page = "SAVE25 VPS sale in stock"
	check(18, model.Active, 1)
	page = "Coupon SAVE25 expired"
	check(24, model.Ended, 0)
}
