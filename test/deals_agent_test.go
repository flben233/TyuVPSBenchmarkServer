package test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"VPSBenchmarkBackend/internal/deals/model"
	"VPSBenchmarkBackend/internal/deals/request"
	"VPSBenchmarkBackend/internal/deals/service"
	"VPSBenchmarkBackend/internal/deals/store"
)

type testBatch struct {
	ID             string `json:"task_id"`
	Type, Selector string
	Affiliates     map[string]model.AffiliateRule // 任务内的商家推广配置
	Hosts          []string                       // 复查与试券域名
	AsOf           time.Time                      `json:"as_of"`
	Items          []testItem
}

type testItem struct {
	ID       string
	Title    string
	Document model.Document
	URLs     []string
	Options  []struct {
		ID uint
		model.OfferTerms
	}
}

// taskServer 用真实的提交、轮询、结果和回收协议回放 Agent 的逐项决策与页面快照。
func taskServer(t *testing.T, answer func(testBatch, testItem) (any, []model.Document)) *httptest.Server {
	t.Helper()
	var jobs sync.Map
	const path = "/internal/deals/tasks"
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" || !strings.HasPrefix(r.URL.Path, path) {
			t.Errorf("unexpected task request: %s", r.URL.Path)
			w.WriteHeader(401)
			return
		}
		if r.URL.Path == path && r.Method == "POST" {
			var b testBatch
			if err := json.NewDecoder(r.Body).Decode(&b); err != nil || len(b.Items) == 0 {
				t.Errorf("invalid task: %v", err)
				w.WriteHeader(422)
				return
			}
			jobs.Store(b.ID, b)
			w.WriteHeader(202)
			return
		}
		id, action, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, path+"/"), "/")
		value, ok := jobs.Load(id)
		if !ok {
			w.WriteHeader(404)
			return
		}
		b := value.(testBatch)
		switch action {
		case "":
			fmt.Fprintf(w, `{"id":%q,"state":"succeeded"}`, id)
		case "ack":
			jobs.Delete(id)
		case "result":
			var results, pages []any
			for _, item := range b.Items {
				data, docs := answer(b, item)
				result := map[string]any{"item_id": item.ID, "status": "accepted"}
				if b.Type == "review" {
					result["review"] = data
				} else {
					result["offers"] = data
				}
				results = append(results, result)
				for _, doc := range docs {
					pages = append(pages, doc)
				}
			}
			if err := json.NewEncoder(w).Encode(map[string]any{"results": results, "documents": pages}); err != nil {
				t.Error(err)
			}
		default:
			t.Errorf("unexpected action: %s", action)
		}
	}))
}

func syncTasks(t *testing.T, p *service.Pipeline) {
	t.Helper()
	for range 2 {
		if err := p.SyncTasks(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
}

/*
TestDealsSnapshotQuotesAndStock
@Description 允许模型用不同语言概括库存；仍关联实际访问的页面并追踪补货。
@Create OpenCode 2026-12-14
@Param t *testing.T 测试上下文
*/
func TestDealsSnapshotQuotesAndStock(t *testing.T) {
	ctx, db, now := context.Background(), openDealsTestDB(t), time.Now().UTC()
	const root = "https://shop.test"
	var restocked atomic.Bool
	api := taskServer(t, func(b testBatch, item testItem) (any, []model.Document) {
		doc := model.Document{ID: "page-" + item.ID, TaskID: b.ID, URL: root, Tool: "browser_snapshot", View: "browser",
			Text: "- heading: Specials\n- generic [ref=e1]: KVM\n- generic [ref=e2]: $21.99/yr\nTokyo 0 Available\nParis 10 Available"}
		if b.Type == "review" {
			return store.Review{Verdict: "valid", URL: root + "/", Quote: "Specials", EvidenceID: doc.ID}, []model.Document{doc}
		}
		if restocked.Load() {
			doc.Text = "Tokyo $20/year in stock"
			return json.RawMessage(`[{"merchant":"Shop","campaign":"Budget","plan":"Tokyo","sku":"Tokyo","availability":"available","price":"20","currency":"USD","billing_months":12,"quote":"$20/year","evidence_url":"https://shop.test"}]`), []model.Document{doc}
		}
		return json.RawMessage(`[
			{"merchant":"Shop","campaign":"Specials","plan":"KVM","price":"21.99","currency":"USD","billing_months":12,"quote":"$21.99/yr","evidence_url":"https://shop.test/"},
			{"merchant":"Shop","campaign":"Wrong","plan":"KVM","price":"21.99","currency":"USD","billing_months":12,"quote":"$21.99/yr","evidence_url":"https://shop.test/?other"},
			{"merchant":"Shop","campaign":"Budget","plan":"Tokyo","sku":"Tokyo","availability":"sold_out","quote":"在庫なし","evidence_url":"https://shop.test"}
		]`), []model.Document{doc}
	})
	defer api.Close()
	cfg := service.Settings{Sources: []service.Source{{ID: "shop", Name: "Shop", Kind: "page", URL: root}}}
	client := &http.Client{Transport: dealsTransport(func(req *http.Request) (*http.Response, error) {
		body := "<main>Specials KVM $21.99/yr Tokyo 0 Available</main>"
		if restocked.Load() {
			body = "<main>Specials KVM $21.99/yr Tokyo $20/year in stock</main>"
		}
		return &http.Response{StatusCode: http.StatusOK, Request: req, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	p, err := service.Open(db, cfg, api.URL, "internal", client)
	if err != nil {
		t.Fatal(err)
	}
	p.Collect(ctx, now)
	if err = p.Publish(ctx, now); err != nil {
		t.Fatal(err)
	}
	syncTasks(t, p)
	var campaigns []model.Campaign
	if err = db.Order("title").Find(&campaigns).Error; err != nil || len(campaigns) != 2 || campaigns[0].State != model.Stock || !campaigns[0].TrackStock || campaigns[1].Title != "Specials" {
		t.Fatalf("unexpected campaigns %+v %v", campaigns, err)
	}
	if err = p.Recheck(ctx, now.Add(7*time.Hour)); err != nil {
		t.Fatal(err)
	}
	syncTasks(t, p)
	var c model.Campaign
	if err = db.First(&c, campaigns[1].ID).Error; err != nil || c.Checked == nil {
		t.Fatalf("root URL review failed: %+v %v", c, err)
	}
	// 无价售罄记录只在自身有证据时创建。首次补货复用原明细并写入首个价格点。
	var old model.Offer
	if err = db.Where("campaign_id = ?", campaigns[0].ID).First(&old).Error; err != nil {
		t.Fatal(err)
	}
	restocked.Store(true)
	later := now.Add(8 * time.Hour)
	p.Collect(ctx, later)
	if err = p.Publish(ctx, later); err != nil {
		t.Fatal(err)
	}
	syncTasks(t, p)
	var offers []model.Offer
	if err = db.Where("campaign_id = ?", campaigns[0].ID).Find(&offers).Error; err != nil || len(offers) != 1 || offers[0].ID != old.ID || offers[0].Terms.Price != "20" || offers[0].Availability != "available" {
		t.Fatalf("wrong restocked options: %+v %v", offers, err)
	}
	var count int64
	if err = db.Model(&model.PricePoint{}).Where("offer_id = ?", old.ID).Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("expected one real price point: %d %v", count, err)
	}
}

/*
TestDealsAgentCrossSource
@Description 论坛、频道和官网链接到同一专页时按活动合并，明确的不同期次仍独立保存。
@Create OpenCode 2026-12-13
@Param t *testing.T 测试上下文
*/
func TestDealsAgentCrossSource(t *testing.T) {
	ctx := context.Background()
	db := openDealsTestDB(t)
	now := time.Now().UTC()
	cfg := service.Settings{
		Sources: []service.Source{
			{ID: "site", Kind: "page", Name: "Shop", URL: "https://shop.test/sale", CampaignName: "Specials"},
			{ID: "forum", Kind: "rss", Name: "Forum", Forum: "forum", URL: "https://forum.test/feed"},
			{ID: "channel", Kind: "telegram", Name: "Channel", OfficialHost: "shop.test", URL: "https://t.me/s/shop"},
		},
	}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "POST":
			w.WriteHeader(202)
		case strings.HasSuffix(r.URL.Path, "/result"):
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/internal/deals/tasks/"), "/result")
			var task model.AgentTask
			if err := db.First(&task, "id = ?", id).Error; err != nil {
				t.Error(err)
				return
			}
			edition := map[string]string{"site": "", "forum": "", "channel": strconv.Itoa(now.Year())}[task.Source]
			fmt.Fprintf(w, `{"documents":[{"url":"https://shop.test/sale","text":"VPS $10 USD per year. Edition B VPS $12 USD per year."}],
			  "results":[{"item_id":%q,"status":"accepted","offers":[
			    {"campaign":%q,"edition":%q,"merchant":"Shop","plan":"VPS","price":"10","currency":"USD","billing_months":12,"evidence_url":"https://shop.test/sale","quote":"VPS $10 USD per year"},
			    {"campaign":"Specials","edition":"Edition B","merchant":"Shop","plan":"VPS","price":"12","currency":"USD","billing_months":12,"evidence_url":"https://shop.test/sale","quote":"Edition B VPS $12 USD per year"}
			  ]}]}`, task.Items[0].ID, task.Source, edition)
		default:
			fmt.Fprintf(w, `{"id":%q,"state":"succeeded"}`, strings.TrimPrefix(r.URL.Path, "/internal/deals/tasks/"))
		}
	}))
	defer api.Close()
	p, err := service.Open(db, cfg, api.URL, "internal", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range cfg.Sources {
		d := model.Document{URL: s.URL, Text: "Winter", Links: []string{"https://shop.test/sale"}, Official: s.Kind == "page"}
		itemID := "post"
		if s.Kind == "page" {
			itemID = "discover"
		}
		if err = db.Create(&model.Candidate{Key: s.ID, ItemID: itemID, SourceID: s.ID, Hash: s.ID, CollectedAt: now, Document: d}).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err = p.Publish(ctx, now); err != nil {
		t.Fatal(err)
	}
	if err = p.SyncTasks(ctx); err != nil {
		t.Fatal(err)
	}
	var applied int64
	if err = db.Model(&model.AgentTask{}).Where("state = ?", "succeeded").Count(&applied).Error; err != nil || applied != 3 {
		t.Fatalf("expected all three sources to complete: %d %v", applied, err)
	}
	var rows []model.Campaign
	if err = db.Find(&rows).Error; err != nil || len(rows) != 2 {
		t.Fatalf("edition mismatch: %+v %v", rows, err)
	}
	var evidence []model.SourceEvidence
	if err = db.Find(&evidence).Error; err != nil || len(evidence) != 6 {
		t.Fatalf("missing source evidence: %+v %v", evidence, err)
	}
}

/*
TestDealsUnlistedLinks
@Description 社区可从实际链接发现商家并访问其子域和任意路径，且非公开地址仍被拒绝。
@Create OpenCode 2026-12-13
@Param t *testing.T 测试上下文
*/
func TestDealsUnlistedLinks(t *testing.T) {
	ctx, db, now := context.Background(), openDealsTestDB(t), time.Now().UTC()
	const entry, sale, product = "https://blog.test/post", "https://vendor.test/sale", "https://shop.vendor.test/plan"
	cfg := service.Settings{Sources: []service.Source{{ID: "forum", Name: "Forum", Kind: "rss", Forum: "let", URL: "https://forum.test/feed"}}}
	api := taskServer(t, func(b testBatch, item testItem) (any, []model.Document) {
		if len(b.Hosts) != 0 {
			t.Error("community batch was granted merchant permissions")
		}
		if item.ID != "first" {
			return nil, nil
		}
		docs := []model.Document{
			{URL: entry, Links: []string{sale}},
			{URL: sale, Text: "VPS $10/year", Official: true, Links: []string{product}},
			{URL: product, Links: []string{product + "/4"}},
			{URL: product + "/4", Links: []string{product + "/5"}},
			{URL: product + "/5", Text: "VPS $10/year"},
			{URL: product + "/fake", Parent: sale, Text: "VPS $10/year"},
			{URL: "http://127.0.0.1/private", Text: "VPS $10/year"},
		}
		var offers []map[string]any
		for _, url := range []string{sale, product + "/5", product + "/fake", "http://127.0.0.1/private"} {
			offers = append(offers, map[string]any{"merchant": "New", "plan": "VPS", "campaign": item.ID + url, "price": "10", "currency": "USD", "billing_months": 12, "purchase_url": product, "quote": "VPS $10/year", "evidence_url": url})
		}
		return offers, docs
	})
	defer api.Close()
	p, err := service.Open(db, cfg, api.URL, "internal", nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, link := range map[string]string{"first": entry, "other": "https://another.test/"} {
		d := model.Document{URL: "https://forum.test/" + k, Links: []string{link}}
		if err = db.Create(&model.Candidate{Key: k, SourceID: "forum", Hash: k, CollectedAt: now, Document: d}).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err = p.Publish(ctx, now); err != nil {
		t.Fatal(err)
	}
	syncTasks(t, p)
	var vendors []model.Vendor
	if err = db.Find(&vendors).Error; err != nil || len(vendors) != 1 || vendors[0].Host != "vendor.test" || vendors[0].Manual || len(vendors[0].Hosts) != 0 || len(vendors[0].Discovered) != 1 {
		t.Fatalf("bad provisional vendor: %+v %v", vendors, err)
	}
	var offers []model.Offer
	if err = db.Find(&offers).Error; err != nil || len(offers) != 3 || offers[0].VerifiedAt != nil || offers[0].Terms.PurchaseURL != product || offers[0].EvidenceRank != 1 {
		t.Fatalf("unexpected evidence or privilege: %+v %v", offers, err)
	}
	// 停用后即使下架最后一条活动，仍保留禁用记录。
	s, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Manage(ctx, 1, request.Manage{Action: "vendor", Key: vendors[0].ID, Disabled: true}); err != nil {
		t.Fatal(err)
	}
	if err = s.Manage(ctx, 1, request.Manage{Action: "remove", ID: offers[0].CampaignID}); err != nil {
		t.Fatal(err)
	}
	if !s.Disabled(ctx, vendors[0].ID) {
		t.Fatal("disabled registration was recycled")
	}
}

/*
TestDealsAgentBatch
@Description 验证同站证据共享、漏答、重启对账、增量记账与重复投递保护。
@Create OpenCode 2026-12-12
@Param t *testing.T 测试上下文
*/
func TestDealsAgentBatch(t *testing.T) {
	ctx := context.Background()
	db := openDealsTestDB(t)
	now := time.Now().UTC()
	var submits, reads atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer internal" {
			t.Error("missing internal auth")
		}
		switch {
		case r.URL.Path == "/internal/deals/tasks":
			submits.Add(1)
			var input map[string]any
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil || len(input["items"].([]any)) != 3 || input["workflow"] != "read announcement" || input["max_fetch"] != float64(64) {
				t.Error("invalid batch")
			}
			w.WriteHeader(202)
		case strings.HasSuffix(r.URL.Path, "/result"):
			fmt.Fprint(w, `{"documents":[{"url":"https://shop.test/sale","text":"VPS Sale $10 USD per year"}],
			"results":[{"item_id":"first","status":"accepted","offers":[{"campaign":"Sale","merchant":"Shop","plan":"VPS","price":"10","currency":"USD","billing_months":12,"evidence_url":"https://shop.test/sale","quote":"VPS Sale $10 USD per year"}]},
			{"item_id":"other","status":"accepted","offers":[{"campaign":"Other","merchant":"Shop","plan":"VPS","price":"10","currency":"USD","billing_months":12,"evidence_url":"https://shop.test/sale","quote":"VPS Sale $10 USD per year"}]}]}`)
		case strings.HasSuffix(r.URL.Path, "/ack"):
			fmt.Fprint(w, `{}`)
		default:
			id := strings.TrimPrefix(r.URL.Path, "/internal/deals/tasks/")
			switch reads.Add(1) {
			case 1:
				fmt.Fprintf(w, `{"id":%q,"state":"running","events":[{"seq":1,"step":"model_started"}],"usage":{"model_calls":1,"input_tokens":123}}`, id)
			case 2:
				// 远端已完成但事件恰好满页，本地必须等到下一页才取结果。
				if r.URL.Query().Get("after_seq") != "1" {
					t.Error("lost event cursor")
				}
				events := make([]model.AgentEvent, 128)
				for i := range events {
					events[i].Seq = i + 2
				}
				data, _ := json.Marshal(events)
				fmt.Fprintf(w, `{"id":%q,"state":"succeeded","events":%s,"usage":{"model_calls":2,"input_tokens":180,"output_tokens":20}}`, id, data)
			default:
				if r.URL.Query().Get("after_seq") != "129" {
					t.Error("lost full event page")
				}
				fmt.Fprintf(w, `{"id":%q,"state":"succeeded","events":[{"seq":130,"step":"succeeded"}],"usage":{"model_calls":2,"input_tokens":180,"output_tokens":20}}`, id)
			}
		}
	}))
	defer api.Close()
	cfg := service.Settings{
		Merchants: []service.Merchant{{ID: "shop", Name: "Shop", Hosts: []string{"shop.test"}}},
		Sources: []service.Source{
			{ID: "news", Kind: "rss", Merchant: "shop", Name: "News", URL: "https://shop.test/feed", Workflow: "read announcement"},
			{ID: "sale", Kind: "page", Merchant: "shop", Name: "Shop", URL: "https://shop.test/sale", CampaignName: "Specials"},
		},
	}
	p, err := service.Open(db, cfg, api.URL, "internal", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = db.Create(&model.SourceProgress{SourceID: "news"}).Error; err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"first", "other", "missing"} {
		d := model.Document{URL: "https://shop.test/" + key, Text: "News", Official: true}
		if key == "first" {
			d.Links = []string{"https://shop.test/sale"}
		}
		if err = db.Create(&model.Candidate{Key: key, SourceID: "news", Hash: key, CollectedAt: now, Document: d}).Error; err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err = p.Publish(ctx, now); err != nil {
			t.Fatal(err)
		}
	}
	if err = p.SyncTasks(ctx); err != nil {
		t.Fatal(err)
	}
	p, err = service.Open(db, service.Settings{}, api.URL, "internal", nil)
	if err != nil {
		t.Fatal(err)
	}
	// 轮询摘要不能携带原文；重启后终态仍需完整请求来验证逐项证据。
	s, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	pending, err := s.Tasks(ctx, true)
	if err != nil || len(pending) != 1 || pending[0].Payload != nil {
		t.Fatalf("unexpected polling payload: count=%d err=%v", len(pending), err)
	}
	for range 3 {
		if err = p.SyncTasks(ctx); err != nil {
			t.Fatal(err)
		}
	}
	var task model.AgentTask
	if err = db.First(&task).Error; err != nil || task.State != "partial" || !task.Ack || len(task.Events) != 130 || submits.Load() != 1 {
		t.Fatalf("task=%+v err=%v", task, err)
	}
	for _, item := range task.Items {
		if item.ID == "first" || item.ID == "other" {
			if len(item.Evidence) != 1 || item.Evidence[0] != "shop.test" {
				t.Fatalf("unexpected evidence: %+v", item)
			}
		} else if len(item.Evidence) > 0 {
			t.Fatalf("other item inherited evidence: %+v", item)
		}
	}
	var progress model.SourceProgress
	if err = db.First(&progress).Error; err != nil || progress.Tokens != 200 || progress.Calls != 2 {
		t.Fatalf("usage=%+v %v", progress, err)
	}
	var rows []model.Campaign
	if err = db.Find(&rows).Error; err != nil || len(rows) != 1 || rows[0].Title != "Specials" {
		t.Fatalf("campaigns=%v %v", rows, err)
	}
	var retries []model.Candidate
	if err = db.Where("retry_after > ?", now).Find(&retries).Error; err != nil || len(retries) != 1 || retries[0].Key != "missing" {
		t.Fatalf("retries=%v %v", retries, err)
	}
}

/*
TestDealsPageBudget
@Description 验证来源导入和合批后的实际投递预算，防止大批次超过 Python 接收上限。
@Create OpenCode 2026-12-15
@Param t *testing.T 测试上下文
*/
func TestDealsPageBudget(t *testing.T) {
	ctx, now := context.Background(), time.Now().UTC()
	const config = `{"sources":[{"id":"news","kind":"rss","name":"News","url":"https://shop.test/feed","max_fetch":%d}]}`
	parse := func(n int) (service.Settings, error) {
		return service.ParseSettings([]byte(fmt.Sprintf(config, n)))
	}
	if _, err := parse(65); err == nil {
		t.Fatal("accepted out-of-range max_fetch")
	}
	// 单条显式预算为 2 时三条共享 6 次；上限适用于整个批次。
	for budget, want := range map[int]int{2: 6, 64: 64} {
		db := openDealsTestDB(t)
		cfg, err := parse(budget)
		if err != nil {
			t.Fatal(err)
		}
		p, err := service.Open(db, cfg, "https://agent.test", "internal", nil)
		if err != nil {
			t.Fatal(err)
		}
		for i := range 3 {
			key := fmt.Sprintf("%d-%d", budget, i)
			if err := db.Create(&model.Candidate{Key: key, SourceID: "news", Hash: key, CollectedAt: now}).Error; err != nil {
				t.Fatal(err)
			}
		}
		if err := p.Publish(ctx, now); err != nil {
			t.Fatal(err)
		}
		var task model.AgentTask
		if err := db.Where("state = ?", "pending").First(&task).Error; err != nil {
			t.Fatal(err)
		}
		var input struct {
			MaxFetch int `json:"max_fetch"` // 合批后的页面预算
		}
		if err := json.Unmarshal(task.Payload, &input); err != nil || len(task.Items) != 3 || input.MaxFetch != want {
			t.Fatalf("source budget %d: items=%d max_fetch=%d err=%v", budget, len(task.Items), input.MaxFetch, err)
		}
	}
}

/*
TestDealsAgentCancellation
@Description 投递前取消时释放占用且不发布晚到的内容。
@Create OpenCode 2026-12-12
@Param t *testing.T 测试上下文
*/
func TestDealsAgentCancellation(t *testing.T) {
	ctx := context.Background()
	db := openDealsTestDB(t)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/cancel") {
			t.Errorf("unexpected %s", r.URL.Path)
		}
		w.WriteHeader(404)
	}))
	defer api.Close()
	cfg := service.Settings{Merchants: []service.Merchant{{ID: "shop", Name: "Shop", Hosts: []string{"shop.test"}}}, Sources: []service.Source{{ID: "sale", Kind: "page", Merchant: "shop", Name: "Sale", URL: "https://shop.test/"}}}
	p, err := service.Open(db, cfg, api.URL, "internal", htmlClient(`<main>Sale</main>`))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	p.Collect(ctx, now)
	if err = p.Publish(ctx, now); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	tasks, err := s.Tasks(ctx, true)
	if err != nil || len(tasks) != 1 || tasks[0].Kind != "discover" {
		t.Fatalf("expected discover: %v %v", tasks, err)
	}
	if err = s.CancelTask(ctx, tasks[0].ID, 12); err != nil {
		t.Fatal(err)
	}
	if err = p.SyncTasks(ctx); err != nil {
		t.Fatal(err)
	}
	var count int64
	if err = db.Model(&model.TaskClaim{}).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("leaked claim %d %v", count, err)
	}
	task, err := s.Task(ctx, tasks[0].ID)
	if err != nil || task.State != "cancelled" || task.Finished == nil {
		t.Fatalf("cancel failed %+v %v", task, err)
	}
	// 升级前处于排队状态的对照任务没有发布权，不能重投或占用正式候选。
	if err = p.Publish(ctx, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	tasks, err = s.Tasks(ctx, true)
	if err != nil || len(tasks) != 1 {
		t.Fatalf("expected a new task: %v %v", tasks, err)
	}
	if err = db.Exec("UPDATE "+task.TableName()+" SET shadow = 1, state = 'queued' WHERE id = ?", tasks[0].ID).Error; err != nil {
		t.Fatal(err)
	}
	syncTasks(t, p)
	task, err = s.Task(ctx, tasks[0].ID)
	if err != nil || task.State != "cancelled" || len(task.Payload) != 0 || task.Items[0].Status != "stale" {
		t.Fatalf("historical task acquired publication rights: %v %v", task.State, err)
	}
}

/*
TestDealsAgentReview
@Description 同一页面的多场活动共享一次复查，分别应用有效、失效和无法确认的结论。
@Create OpenCode 2026-12-12
@Param t *testing.T 测试上下文
*/
func TestDealsAgentReview(t *testing.T) {
	ctx := context.Background()
	db := openDealsTestDB(t)
	now := time.Now().UTC()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "POST":
			var b map[string]any
			if err := json.NewDecoder(r.Body).Decode(&b); err != nil || b["type"] != "review" || len(b["items"].([]any)) != 3 {
				t.Error("not a batch review")
			}
			w.WriteHeader(202)
		case strings.HasSuffix(r.URL.Path, "/result"):
			fmt.Fprint(w, `{"documents":[{"url":"https://shop.test/","text":"Winter Sale expired. Summer Sale available. Autumn Sale."}],
			"results":[{"item_id":"1","status":"accepted","review":{"verdict":"invalid","quote":"Winter Sale expired","url":"https://shop.test/"}},
			{"item_id":"2","status":"accepted","review":{"verdict":"valid","quote":"Summer Sale available","url":"https://shop.test/"}},
			{"item_id":"3","status":"accepted","review":{"verdict":"unknown","quote":"Summer Sale available","url":"https://shop.test/"}}]}`)
		default:
			fmt.Fprintf(w, `{"state":"succeeded","id":%q}`, strings.TrimPrefix(r.URL.Path, "/internal/deals/tasks/"))
		}
	}))
	defer api.Close()
	cfg := service.Settings{Merchants: []service.Merchant{{ID: "shop", Name: "Shop", Hosts: []string{"shop.test"}}}, Sources: []service.Source{{ID: "sale", Kind: "page", Merchant: "shop", Name: "Sale", URL: "https://shop.test/"}}}
	p, err := service.Open(db, cfg, api.URL, "internal", nil)
	if err != nil {
		t.Fatal(err)
	}
	for idx, title := range []string{"Winter Sale", "Summer Sale", "Autumn Sale"} {
		c := model.Campaign{ID: uint(idx + 1), Title: title, Key: title, State: model.Active, MerchantID: "shop", Merchant: "Shop", Confirmed: now, FirstSeen: now}
		if err = db.Create(&c).Error; err != nil {
			t.Fatal(err)
		}
		if err = db.Create(&model.Offer{CampaignID: c.ID, Key: title, Terms: model.OfferTerms{Plan: "VPS", PurchaseURL: "https://shop.test/"}}).Error; err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err = p.Recheck(ctx, now); err != nil {
			t.Fatal(err)
		}
	}
	if err = db.Model(&model.Campaign{}).Where("id = 2").Updates(map[string]any{"state": model.Removed, "revision": 1}).Error; err != nil {
		t.Fatal(err)
	}
	if err = p.SyncTasks(ctx); err != nil {
		t.Fatal(err)
	}
	var campaigns []model.Campaign
	if err = db.Order("id").Find(&campaigns).Error; err != nil || len(campaigns) != 3 || campaigns[0].State != model.Ended || campaigns[1].State != model.Removed || campaigns[1].Checked != nil || campaigns[2].Verified != nil || !campaigns[2].NextCheck.After(now) {
		t.Fatalf("unexpected result %+v %v", campaigns, err)
	}
}

/*
TestDealsLargeReview
@Description 复现开发库 140 套餐与九场普通活动同批的场景；大活动单独复查，整场一次生效。
@Create OpenCode 2026-12-15
@Param t *testing.T 测试上下文
*/
func TestDealsLargeReview(t *testing.T) {
	ctx, db, now := context.Background(), openDealsTestDB(t), time.Now().UTC()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	api := taskServer(t, func(b testBatch, i testItem) (any, []model.Document) {
		r := store.Review{Verdict: "valid"}
		if i.ID == "1" {
			if len(b.Items) != 1 || len(i.Options) != 140 {
				t.Errorf("large campaign: %d items / %d plans", len(b.Items), len(i.Options))
			}
			for _, o := range i.Options {
				r.Options = append(r.Options, store.OptionReview{ID: o.ID, Availability: "available"})
			}
		} else if len(b.Items) != 9 {
			t.Errorf("ordinary campaigns: %d", len(b.Items))
		}
		return r, nil
	})
	defer api.Close()
	p, err := service.Open(db, service.Settings{Sources: []service.Source{{ID: "sale", Kind: "page", Name: "Shop", URL: "https://shop.test/"}}}, api.URL, "internal", nil)
	must(err)
	for n := 1; n <= 10; n++ {
		c := model.Campaign{Key: strconv.Itoa(n), State: model.Stock, MerchantID: "auto:shop.test", Confirmed: now, Title: "Sale"}
		must(db.Create(&c).Error)
		count := 1
		if n == 1 {
			count = 140
		}
		for j := range count {
			must(db.Create(&model.Offer{Key: fmt.Sprintf("%d-%d", n, j), CampaignID: c.ID, MerchantID: c.MerchantID, Availability: "sold_out"}).Error)
		}
	}
	must(p.Recheck(ctx, now))
	syncTasks(t, p)
	var changed, confirmed int64
	must(db.Model(&model.Offer{}).Where("campaign_id=1 AND availability='available'").Count(&changed).Error)
	must(db.Model(&model.Campaign{}).Where("revision=1 AND checked IS NOT NULL").Count(&confirmed).Error)
	if changed != 140 || confirmed != 10 {
		t.Fatalf("plans changed=%d campaigns checked=%d", changed, confirmed)
	}
}

/*
TestDealsInvalidTaskIsolation
@Description 失败批次自动拆单，永久错误只暂停异常版本；临时失败翻倍退避，内容更新立即解除暂停。
@Create OpenCode 2026-12-15
@Param t *testing.T 测试上下文
*/
func TestDealsInvalidTaskIsolation(t *testing.T) {
	ctx, db, now := context.Background(), openDealsTestDB(t), time.Now().UTC()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var posts atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			fmt.Fprintf(w, `{"id":%q,"state":"failed","error":"model_rate_limit:429"}`, strings.TrimPrefix(r.URL.Path, "/internal/deals/tasks/"))
			return
		}
		if strings.HasSuffix(r.URL.Path, "/ack") {
			return
		}
		var b testBatch
		if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
			t.Error(err)
			return
		}
		posts.Add(1)
		if len(b.Items) > 1 || b.Items[0].ID == "bad" {
			w.WriteHeader(422)
			return
		}
		w.WriteHeader(202)
	}))
	defer api.Close()
	p, err := service.Open(db, service.Settings{Sources: []service.Source{{ID: "news", Kind: "rss", Name: "News", URL: "https://shop.test/feed"}}}, api.URL, "internal", nil)
	must(err)
	s, err := store.Open(db)
	must(err)
	for _, key := range []string{"bad", "other"} {
		must(s.SaveCandidate(ctx, model.Candidate{Key: key, SourceID: "news", Hash: "v1", CollectedAt: now, Document: model.Document{URL: "https://shop.test/" + key}}))
	}
	for round := range 2 {
		must(p.Publish(ctx, now.Add(time.Duration(round)*time.Hour)))
		syncTasks(t, p)
	}
	bad, err := s.GetCandidate(ctx, "bad")
	must(err)
	other, err := s.GetCandidate(ctx, "other")
	must(err)
	if posts.Load() != 3 || bad.RetryMode != model.RetryBlocked || bad.ProcessedHash != "" || other.RetryMode != "" || other.RetryAfter.Before(now.Add(30*time.Minute)) {
		t.Fatalf("posts=%d blocked=%q other=%q retry=%s", posts.Load(), bad.RetryMode, other.RetryMode, other.RetryAfter)
	}
	pending, err := s.ListPendingCandidates(ctx, now, now.Add(48*time.Hour), 10)
	must(err)
	if len(pending) != 1 || pending[0].Key != "other" {
		t.Fatal("invalid version kept being scheduled")
	}
	bad.Hash = "v2"
	must(s.SaveCandidate(ctx, bad))
	pending, err = s.ListPendingCandidates(ctx, now, now, 10)
	must(err)
	if len(pending) != 1 || pending[0].Hash != "v2" || pending[0].RetryFailures != 0 {
		t.Fatal("new version inherited a failed version's block")
	}
}

/*
TestDealsQueueCapacity
@Description 复查通道满载仍可上新；在途重复调度不超量，失效的整批任务不投递给模型。
@Create OpenCode 2026-12-15
@Param t *testing.T 测试上下文
*/
func TestDealsQueueCapacity(t *testing.T) {
	ctx, db, now := context.Background(), openDealsTestDB(t), time.Now().UTC()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var submitted atomic.Int32
	api := taskServer(t, func(b testBatch, i testItem) (any, []model.Document) {
		if b.Type != "review" {
			t.Error("obsolete candidate was submitted")
		}
		submitted.Add(1)
		return store.Review{Verdict: "valid"}, nil
	})
	defer api.Close()
	cfg := service.Settings{}
	for n := range 8 {
		id := fmt.Sprintf("sale%d", n)
		cfg.Sources = append(cfg.Sources, service.Source{ID: id, Kind: "page", Name: id, URL: "https://" + id + ".test/"})
	}
	p, err := service.Open(db, cfg, api.URL, "internal", htmlClient(`<main>Sale</main>`))
	must(err)
	for _, src := range cfg.Sources {
		must(db.Create(&model.Campaign{Key: src.ID, State: model.Active, MerchantID: "auto:" + src.ID + ".test", Confirmed: now, Title: "Sale"}).Error)
	}
	for range 2 {
		must(p.Recheck(ctx, now))
	}
	p.Collect(ctx, now)
	must(p.Publish(ctx, now))
	var claims int64
	must(db.Model(&model.TaskClaim{}).Count(&claims).Error)
	if claims != 12 {
		t.Fatalf("expected two independent lanes, claimed %d", claims)
	}
	// 模拟已排队但尚未投递的所有候选都换版。
	must(db.Exec("UPDATE deals_candidates SET hash='changed'").Error)
	syncTasks(t, p)
	must(db.Model(&model.TaskClaim{}).Count(&claims).Error)
	if submitted.Load() != 6 || claims != 0 {
		t.Fatalf("reviewed %d, claims left %d", submitted.Load(), claims)
	}
	must(p.Recheck(ctx, now))
	syncTasks(t, p)
	if submitted.Load() != 8 {
		t.Fatal("remaining campaigns were not scheduled after capacity returned")
	}
}

/*
TestDealsReviewScheduling
@Description 混合入口组批只投递可核验活动；缺少证据按周期退避，超预算和工具故障区别处理。
@Create OpenCode 2026-12-14
@Param t *testing.T 测试上下文
*/
func TestDealsReviewScheduling(t *testing.T) {
	ctx, db := context.Background(), openDealsTestDB(t)
	now := time.Now().UTC()
	t.Setenv("DEALS_RECHECK_INTERVAL", "6h")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	api := taskServer(t, func(b testBatch, i testItem) (any, []model.Document) {
		expected := map[string]string{
			"1": "https://shop.test/", "2": "https://shop.test/cart", "3": "https://shop.test/item",
			"4": "https://unknown.test/item", "6": "https://promo.test/cart",
		}
		if len(i.Options) != 1 || len(i.URLs) != 1 || i.URLs[0] != expected[i.ID] {
			t.Errorf("unexpected review batch: %+v", b)
		}
		return store.Review{Verdict: "unknown"}, nil
	})
	defer api.Close()
	p, err := service.Open(db, service.Settings{Sources: []service.Source{
		{ID: "news", Kind: "rss", Name: "Forum", URL: "https://forum.test/feed"},
		{ID: "paused", Kind: "rss", Name: "Paused", URL: "https://paused.test/feed"},
		{ID: "coupon", Kind: "rss", Name: "Cart", URL: "https://promo.test/feed", OfficialHost: "promo.test"},
	}}, api.URL, "internal", nil)
	must(err)
	must(db.Create(&model.SourceProgress{SourceID: "paused", Disabled: true}).Error)
	must(db.Create(&model.Vendor{ID: "auto:shop.test", Host: "shop.test", Name: "Shop"}).Error)
	for n, url := range []string{"", "https://shop.test/cart", "https://shop.test/item", "https://unknown.test/item", "https://shop.test/paused", "https://promo.test/cart"} {
		c := model.Campaign{Key: strconv.Itoa(n), MerchantID: "auto:shop.test", State: model.Active, Confirmed: now, Title: "Sale"}
		source := "news"
		if n == 3 {
			c.MerchantID = "unresolved"
		}
		if n == 4 {
			source = "paused"
		}
		if n == 5 {
			source, c.MerchantID = "coupon", "auto:promo.test"
		}
		must(db.Create(&c).Error)
		o := model.Offer{CampaignID: c.ID, Key: c.Key, Terms: model.OfferTerms{PurchaseURL: url}}
		if n == 5 {
			months := 12
			o.Terms.Plan, o.Terms.Coupon, o.Terms.Currency, o.Terms.BillingMonths = "VPS", "SAVE", "USD", &months
		}
		must(db.Create(&o).Error)
		must(db.Create(&model.SourceEvidence{DealID: o.ID, Key: c.Key, Kind: "community", SourceID: source}).Error)
	}
	must(p.Recheck(ctx, now))
	syncTasks(t, p)
	var rows []model.Campaign
	must(db.Order("id").Find(&rows).Error)
	for _, c := range rows {
		if !c.Confirmed.Equal(now) || c.Checked != nil || c.NextCheck.Before(now.Add(6*time.Hour)) || (c.ID != 5) != (c.ReviewFailures == 1) {
			t.Fatalf("unexpected scheduling: %+v", c)
		}
	}
	s, err := store.Open(db)
	must(err)
	c := rows[2]
	for _, step := range []struct {
		reason string
		delay  time.Duration
	}{{"transient", 4 * time.Hour}, {"budget", 24 * time.Hour}} {
		must(s.DelayReview(ctx, c, now, step.reason))
		must(db.First(&c, c.ID).Error)
		if !c.NextCheck.Equal(now.Add(step.delay)) {
			t.Fatalf("%s: %+v", step.reason, c)
		}
	}
	must(s.Reviewed(ctx, c, store.Review{Verdict: "valid", Method: "website"}, now))
	must(db.First(&c, c.ID).Error)
	if c.ReviewFailures != 0 || !c.NextCheck.Equal(now.Add(6*time.Hour)) {
		t.Fatalf("backoff not reset: %+v", c)
	}
}

/*
TestDealsSoftToolFailureAllowsSkippedAnd404NoTransient
@Description 验证可降级的 fetch 拦截不会连坐同批跳过项，且复查 404 不触发 15 分钟短退避。
@Create Antigravity 2026-12-31
@Param t *testing.T 测试上下文
*/
func TestDealsSoftToolFailureAllowsSkippedAnd404NoTransient(t *testing.T) {
	ctx, db, now := context.Background(), openDealsTestDB(t), time.Now().UTC()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var phase string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/internal/deals/tasks":
			w.WriteHeader(202)
		case strings.HasSuffix(r.URL.Path, "/ack"):
			fmt.Fprint(w, `{}`)
		case strings.HasSuffix(r.URL.Path, "/result"):
			if phase == "review" {
				fmt.Fprint(w, `{"documents":[],"results":[{"item_id":"1","status":"retry"}]}`)
			} else {
				fmt.Fprint(w, `{"documents":[],"results":[{"item_id":"skip-me","status":"skipped"}]}`)
			}
		default:
			id := strings.TrimPrefix(r.URL.Path, "/internal/deals/tasks/")
			errCode := "robots_disallowed"
			if phase == "hard" {
				errCode = "TimeoutError"
			} else if phase == "review" {
				errCode = "http_404"
			}
			fmt.Fprintf(w, `{"id":%q,"state":"succeeded","events":[{"seq":1,"step":"tool_failed","tool":"fetch","error":%q},{"seq":2,"step":"succeeded"}],"usage":{"model_calls":1}}`, id, errCode)
		}
	}))
	defer api.Close()
	cfg := service.Settings{Sources: []service.Source{{ID: "forum", Name: "Forum", Kind: "rss", URL: "https://forum.test/feed"}}}
	p, err := service.Open(db, cfg, api.URL, "internal", nil)
	must(err)

	// 1. 软拦截（robots_disallowed）不应阻止同批 skipped 条目正常消费。
	phase = "soft"
	must(db.Create(&model.Candidate{
		Key: "skip-me", SourceID: "forum", Hash: "h1", CollectedAt: now,
		Document: model.Document{URL: "https://forum.test/1", Text: "discussion only"},
	}).Error)
	must(p.Publish(ctx, now))
	syncTasks(t, p)
	var c1 model.Candidate
	must(db.Where("key = ?", "skip-me").First(&c1).Error)
	if c1.ProcessedHash != "h1" {
		t.Fatalf("soft tool failure wrongly blocked skipped candidate: %+v", c1)
	}

	// 2. 硬故障（TimeoutError）仍应阻止 skipped 条目被消费。
	phase = "hard"
	must(db.Model(&model.Candidate{}).Where("key = ?", "skip-me").Updates(map[string]any{"hash": "h2", "processed_hash": "", "retry_after": time.Time{}}).Error)
	must(p.Publish(ctx, now))
	syncTasks(t, p)
	must(db.Where("key = ?", "skip-me").First(&c1).Error)
	if c1.ProcessedHash != "" || !c1.RetryAfter.After(now) {
		t.Fatalf("hard tool failure should schedule retry instead of skipping: %+v", c1)
	}

	// 3. 复查遇到 http_404 不应归类为 transient（15 分钟短退避），应走正常复查周期。
	phase = "review"
	camp := model.Campaign{Key: "c404", MerchantID: "auto:shop.test", State: model.Active, Confirmed: now, Title: "404 Sale"}
	must(db.Create(&camp).Error)
	off := model.Offer{CampaignID: camp.ID, Key: "o404", Terms: model.OfferTerms{PurchaseURL: "https://shop.test/gone"}}
	must(db.Create(&off).Error)
	must(db.Create(&model.SourceEvidence{DealID: off.ID, Key: "e404", Kind: "community", SourceID: "forum"}).Error)
	must(p.Recheck(ctx, now))
	syncTasks(t, p)
	must(db.First(&camp, camp.ID).Error)
	if camp.NextCheck.Before(now.Add(6 * time.Hour)) {
		t.Fatalf("http_404 review should not use short transient backoff: next_check=%v", camp.NextCheck)
	}
}

/*
TestDealsSameBatchCatalogAndObservedHost
@Description 验证同批多条同商家候选共享入库前目录水位、社区引文可借助实抓页面归属商家以及拒因摘要记录。
@Create Antigravity 2027-01-01
@Param t *testing.T 测试上下文
*/
func TestDealsSameBatchCatalogAndObservedHost(t *testing.T) {
	ctx, db, now := context.Background(), openDealsTestDB(t), time.Now().UTC()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/internal/deals/tasks":
			w.WriteHeader(202)
		case strings.HasSuffix(r.URL.Path, "/ack"):
			fmt.Fprint(w, `{}`)
		case strings.HasSuffix(r.URL.Path, "/result"):
			fmt.Fprint(w, `{
				"catalog": {"nocser.test": 0, "enderhost.test": 0},
				"documents": [
					{"url": "https://www.nocser.test/dedi", "text": "Dedi $50/mo"},
					{"url": "https://www.nocser.test/vps", "text": "VPS $13/mo"},
					{"url": "https://billing.enderhost.test/cart", "text": "NY KVM $29.38/yr"}
				],
				"results": [
					{"item_id": "nocser-1", "status": "accepted", "offers": [{"merchant": "Nocser", "campaign": "Dedi Sale", "plan": "Dedi 1", "price": "50", "currency": "USD", "billing_months": 1, "official_url": "https://www.nocser.test/", "purchase_url": "https://www.nocser.test/dedi", "evidence_url": "https://www.nocser.test/dedi", "quote": "Dedi $50/mo"}]},
					{"item_id": "nocser-2", "status": "accepted", "offers": [{"merchant": "Nocser", "campaign": "VPS Sale", "plan": "VPS 2C", "price": "13", "currency": "USD", "billing_months": 1, "official_url": "https://www.nocser.test/", "purchase_url": "https://www.nocser.test/vps", "evidence_url": "https://www.nocser.test/vps", "quote": "VPS $13/mo"}]},
					{"item_id": "ender-1", "status": "accepted", "offers": [{"merchant": "EnderHost", "campaign": "Christmas Sale", "plan": "NY KVM 4GB", "price": "29.38", "currency": "USD", "billing_months": 12, "official_url": "https://enderhost.test/", "purchase_url": "https://billing.enderhost.test/cart", "evidence_url": "https://forum.test/ender", "quote": "NY KVM $29.38/yr"}]},
					{"item_id": "bad-ev", "status": "accepted", "offers": [{"merchant": "Ghost", "campaign": "Ghost", "plan": "VPS", "price": "5", "currency": "USD", "billing_months": 1, "evidence_url": "https://missing.test/404", "quote": "VPS $5"}]}
				]
			}`)
		default:
			id := strings.TrimPrefix(r.URL.Path, "/internal/deals/tasks/")
			fmt.Fprintf(w, `{"id":%q,"state":"succeeded","events":[{"seq":1,"step":"succeeded"}],"usage":{"model_calls":2}}`, id)
		}
	}))
	defer api.Close()
	cfg := service.Settings{Sources: []service.Source{{ID: "forum", Name: "Forum", Kind: "rss", URL: "https://forum.test/feed"}}}
	p, err := service.Open(db, cfg, api.URL, "internal", nil)
	must(err)

	// ender-1 的论坛原帖 Links 刻意不包含 enderhost.test，模拟论坛页链接截断场景。
	for _, row := range []struct {
		key, url, text string
	}{
		{"nocser-1", "https://forum.test/nocser1", "Dedi $50/mo"},
		{"nocser-2", "https://forum.test/nocser2", "VPS $13/mo"},
		{"ender-1", "https://forum.test/ender", "NY KVM $29.38/yr"},
		{"bad-ev", "https://forum.test/bad", "Ghost $5"},
	} {
		must(db.Create(&model.Candidate{
			Key: row.key, SourceID: "forum", Hash: row.key, CollectedAt: now,
			Document: model.Document{URL: row.url, Text: row.text, Links: []string{row.url}},
		}).Error)
	}
	must(p.Publish(ctx, now))
	syncTasks(t, p)

	var task model.AgentTask
	must(db.First(&task).Error)
	byID := map[string]model.TaskItem{}
	for _, it := range task.Items {
		byID[it.ID] = it
	}
	for _, okID := range []string{"nocser-1", "nocser-2", "ender-1"} {
		if byID[okID].Status != "applied" {
			t.Fatalf("%s expected applied, got %+v", okID, byID[okID])
		}
	}
	if byID["bad-ev"].Status != "retry" || byID["bad-ev"].Summary != "evidence_mismatch" {
		t.Fatalf("bad-ev expected retry with evidence_mismatch, got %+v", byID["bad-ev"])
	}
	var count int64
	must(db.Model(&model.Campaign{}).Where("merchant_id = ?", "auto:nocser.test").Count(&count).Error)
	if count != 2 {
		t.Fatalf("expected 2 nocser campaigns in same batch, got %d", count)
	}
	must(db.Model(&model.Campaign{}).Where("merchant_id = ?", "auto:enderhost.test").Count(&count).Error)
	if count != 1 {
		t.Fatalf("expected 1 enderhost campaign from observed page host, got %d", count)
	}
}

/*
TestDealsReviewUpdatesAffiliateAfterMerchantChange
@Description 验证商家更新 AFF 规则后，下次复查会收到新规则并刷新活动套餐的推广链接与版本号。
@Create Antigravity 2027-01-01
@Param t *testing.T 测试上下文
*/
func TestDealsReviewUpdatesAffiliateAfterMerchantChange(t *testing.T) {
	ctx, db, now := context.Background(), openDealsTestDB(t), time.Now().UTC()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const product = "https://shop.test/cart.php?pid=9"
	const newAff = "https://shop.test/aff.php?aff=999&pid=9"
	var sawAffiliateRule bool
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/internal/deals/tasks":
			var input struct {
				Kind       string                         `json:"type"`
				Affiliates map[string]model.AffiliateRule `json:"affiliates"`
			}
			must(json.NewDecoder(r.Body).Decode(&input))
			if input.Kind == "review" && input.Affiliates["shop.test"].URL == "https://shop.test/aff.php?aff=999" {
				sawAffiliateRule = true
			}
			w.WriteHeader(202)
		case strings.HasSuffix(r.URL.Path, "/ack"):
			fmt.Fprint(w, `{}`)
		case strings.HasSuffix(r.URL.Path, "/result"):
			fmt.Fprintf(w, `{"documents":[{"url":%q,"text":"$10/yr"}],"results":[{"item_id":"1","status":"accepted","review":{"verdict":"valid","reason":"ok","url":%q,"quote":"$10/yr","options":[{"id":1,"availability":"available","affiliate_url":%q}]}}]}`, product, product, newAff)
		default:
			id := strings.TrimPrefix(r.URL.Path, "/internal/deals/tasks/")
			fmt.Fprintf(w, `{"id":%q,"state":"succeeded","events":[{"seq":1,"step":"succeeded"}],"usage":{"model_calls":1}}`, id)
		}
	}))
	defer api.Close()

	cfg := service.Settings{
		Merchants: []service.Merchant{{
			ID: "shop", Name: "Shop", Hosts: []string{"shop.test"},
			Affiliate: &model.AffiliateRule{URL: "https://shop.test/aff.php?aff=999", Rule: "append &pid=<pid>"},
		}},
		Sources: []service.Source{{ID: "sale", Name: "Shop", Kind: "page", Merchant: "shop", URL: "https://shop.test/sale"}},
	}
	p, err := service.Open(db, cfg, api.URL, "internal", nil)
	must(err)

	camp := model.Campaign{Key: "k1", MerchantID: "shop", Merchant: "Shop", Title: "Sale", State: model.Active, Confirmed: now, Changed: now, NextCheck: now}
	must(db.Create(&camp).Error)
	months := 12
	off := model.Offer{
		CampaignID: camp.ID, MerchantID: "shop", Merchant: "Shop", Key: "o1",
		Availability: "available",
		AffiliateURL: "https://shop.test/aff.php?aff=111&pid=9", AffiliateVersion: "old-version",
		Terms: model.OfferTerms{Plan: "KVM", Price: "10", Currency: "USD", BillingMonths: &months, PurchaseURL: product},
	}
	must(db.Create(&off).Error)
	must(db.Create(&model.SourceEvidence{DealID: off.ID, Key: "e1", Kind: "website", SourceID: "sale", URL: product}).Error)

	// 复查前因规则版本已变，对外列表应先回退直链。
	before, _, err := p.List(ctx, request.ListDealsRequest{Page: 1, PageSize: 10}, now)
	must(err)
	if len(before) != 1 || before[0].PurchaseURL != product || before[0].Affiliate {
		t.Fatalf("expected direct URL fallback before review, got %+v", before)
	}

	must(p.Recheck(ctx, now))
	syncTasks(t, p)
	if !sawAffiliateRule {
		t.Fatal("review batch did not receive merchant affiliate rule")
	}

	after, _, err := p.List(ctx, request.ListDealsRequest{Page: 1, PageSize: 10}, now)
	must(err)
	if len(after) != 1 || after[0].PurchaseURL != newAff || !after[0].Affiliate {
		t.Fatalf("expected refreshed affiliate URL after review, got %+v", after)
	}
	var refreshed model.Offer
	must(db.First(&refreshed, off.ID).Error)
	if refreshed.Terms.PurchaseURL != product || refreshed.AffiliateURL != newAff {
		t.Fatalf("direct purchase_url or affiliate_url corrupted: %+v", refreshed)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

/*
TestDealsFingerprintReviewBypassAndFallback
@Description 验证通用 HTML 清洗忽略脚本与隐藏表单、指纹无变化跳过 LLM、内容变化/403/优惠码超 48h 兜底回退 LLM 及过滤社区域名。
@Create Antigravity 2027-01-02
@Param t *testing.T 测试上下文
*/
func TestDealsFingerprintReviewBypassAndFallback(t *testing.T) {
	ctx, db, now := context.Background(), openDealsTestDB(t), time.Now().UTC()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	// 1. 通用 HTML 清洗：忽略 script、hidden token、属性变化和空白抖动，过滤过短的挑战页。
	htmlA := []byte(`<html><body><input type="hidden" name="token" value="aaa111"><script>var nonce="123";</script><main><h1>KVM-2G VPS Deal</h1><p>2 vCPU, 2GB RAM, 40GB NVMe SSD, 2TB Bandwidth, Los Angeles DC, $12.99/year, In Stock, instant deployment available now.</p></main></body></html>`)
	htmlB := []byte(`<html><body><input type="hidden" name="token" value="zzz999"><script>var nonce="999";</script><main>  <h1>KVM-2G   VPS Deal</h1>   <p>2 vCPU, 2GB RAM, 40GB NVMe SSD, 2TB Bandwidth, Los Angeles DC, $12.99/year, In Stock, instant deployment available now.</p></main></body></html>`)
	cleanA, okA := service.CleanHTMLForFingerprint(htmlA)
	cleanB, okB := service.CleanHTMLForFingerprint(htmlB)
	if !okA || !okB || cleanA != cleanB {
		t.Fatalf("expected identical normalized text, got ok=(%v,%v) A=%q B=%q", okA, okB, cleanA, cleanB)
	}
	if _, okShort := service.CleanHTMLForFingerprint([]byte(`<html><body>Just a moment...</body></html>`)); okShort {
		t.Fatal("expected short anti-bot shell to be rejected")
	}

	// 2. 端到端流程：review 返回 check_urls（混入论坛域名）-> 过滤论坛域并算基准指纹 -> 无变化跳过 LLM -> 变化或超 48h 回退 LLM。
	const product = "https://shop.test/cart.php?pid=7"
	const forumPost = "https://forum.test/t/123"
	currentHTML := htmlA
	currentStatus := http.StatusOK
	reviewTasks := 0

	httpClient := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() == product {
			return &http.Response{
				StatusCode: currentStatus,
				Header:     http.Header{"Content-Type": []string{"text/html"}},
				Body:       io.NopCloser(bytes.NewReader(currentHTML)),
				Request:    req,
			}, nil
		}
		return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("")), Request: req}, nil
	})}

	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/internal/deals/tasks":
			reviewTasks++
			w.WriteHeader(202)
		case strings.HasSuffix(r.URL.Path, "/ack"):
			fmt.Fprint(w, `{}`)
		case strings.HasSuffix(r.URL.Path, "/result"):
			fmt.Fprintf(w, `{"documents":[{"url":%q,"text":"$12.99/yr"}],"results":[{"item_id":"1","status":"accepted","review":{"verdict":"valid","reason":"ok","url":%q,"quote":"$12.99/yr","check_urls":[%q,%q]}}]}`, product, product, product, forumPost)
		default:
			id := strings.TrimPrefix(r.URL.Path, "/internal/deals/tasks/")
			fmt.Fprintf(w, `{"id":%q,"state":"succeeded","events":[{"seq":1,"step":"succeeded"}],"usage":{"model_calls":1}}`, id)
		}
	}))
	defer api.Close()

	cfg := service.Settings{
		Merchants: []service.Merchant{{ID: "shop", Name: "Shop", Hosts: []string{"shop.test"}}},
		Sources: []service.Source{
			{ID: "sale", Name: "Shop", Kind: "page", Merchant: "shop", URL: "https://shop.test/sale"},
			{ID: "forum", Name: "Forum", Kind: "rss", URL: "https://forum.test/feed"},
		},
	}
	p, err := service.Open(db, cfg, api.URL, "internal", httpClient)
	must(err)

	camp := model.Campaign{Key: "k1", MerchantID: "shop", Merchant: "Shop", Title: "Sale", State: model.Active, Confirmed: now, Changed: now, NextCheck: now}
	must(db.Create(&camp).Error)
	months := 12
	off := model.Offer{
		CampaignID: camp.ID, MerchantID: "shop", Merchant: "Shop", Key: "o1",
		Availability: "available",
		Terms:        model.OfferTerms{Plan: "KVM-2G", Price: "12.99", Currency: "USD", BillingMonths: &months, Coupon: "SAVE10", PurchaseURL: product},
	}
	must(db.Create(&off).Error)
	must(db.Create(&model.SourceEvidence{DealID: off.ID, Key: "e1", Kind: "website", SourceID: "sale", URL: product}).Error)

	// 首次复查：无 CheckURLs -> 走 LLM，返回 check_urls（自动剔除 forum.test）并生成 ReviewHash。
	must(p.Recheck(ctx, now))
	syncTasks(t, p)
	if reviewTasks != 1 {
		t.Fatalf("expected 1 LLM review task on initial run, got %d", reviewTasks)
	}
	var c model.Campaign
	must(db.First(&c, camp.ID).Error)
	if len(c.CheckURLs) != 1 || c.CheckURLs[0] != product || c.ReviewHash == "" || c.LastAIReview == nil {
		t.Fatalf("expected sanitized CheckURLs and ReviewHash, got %+v", c)
	}

	// 6 小时后：仅隐藏 token/script 变化，可见正文不变 -> 指纹命中，0 LLM 任务，直接续期。
	currentHTML = htmlB
	t6h := c.NextCheck.Add(time.Second)
	must(p.Recheck(ctx, t6h))
	if reviewTasks != 1 {
		t.Fatalf("expected fingerprint bypass (0 new LLM tasks), got %d", reviewTasks)
	}
	must(db.First(&c, camp.ID).Error)
	if !c.Confirmed.Equal(t6h) || !c.NextCheck.Equal(t6h.Add(6*time.Hour)) {
		t.Fatalf("expected fingerprint renewal at +6h, got %+v", c)
	}

	// 12 小时后：目标站返回 403 -> 回退 LLM 复查。
	currentStatus = http.StatusForbidden
	t12h := c.NextCheck.Add(time.Second)
	must(p.Recheck(ctx, t12h))
	syncTasks(t, p)
	if reviewTasks != 2 {
		t.Fatalf("expected fallback to LLM on HTTP 403, got %d", reviewTasks)
	}

	// 恢复 200 并更新基准指纹，模拟含优惠码活动超过 48h 未经 AI 复查 -> 强制回退 LLM。
	currentStatus = http.StatusOK
	currentHTML = htmlB
	t18h := t12h.Add(6 * time.Hour)
	must(db.Model(&model.Campaign{}).Where("id = ?", camp.ID).Updates(map[string]any{
		"last_ai_review": t18h.Add(-49 * time.Hour),
		"next_check":     t18h,
	}).Error)
	must(p.Recheck(ctx, t18h))
	syncTasks(t, p)
	if reviewTasks != 3 {
		t.Fatalf("expected coupon campaign >48h fallback to LLM, got %d", reviewTasks)
	}
}
