package test

import (
	"context"
	"encoding/json"
	"fmt"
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
	Cart           bool
	Hosts          []string  // 复查与试券域名
	AsOf           time.Time `json:"as_of"`
	Items          []testItem
}

type testItem struct {
	ID       string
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
@Description 快照报价必须逐字命中；根地址拼写等价，不能放宽查询参数或把非零库存当作售罄。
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
			{"merchant":"Shop","campaign":"Spliced","plan":"KVM","price":"21.99","currency":"USD","billing_months":12,"quote":"KVM $21.99/yr","evidence_url":"https://shop.test"},
			{"merchant":"Shop","campaign":"Wrong","plan":"KVM","price":"21.99","currency":"USD","billing_months":12,"quote":"$21.99/yr","evidence_url":"https://shop.test/?other"},
			{"merchant":"Shop","campaign":"Budget","plan":"Tokyo","sku":"Tokyo","availability":"sold_out","quote":"Tokyo 0 Available","evidence_url":"https://shop.test"},
			{"merchant":"Shop","campaign":"Budget","plan":"London","availability":"sold_out","quote":"0 Available","evidence_url":"https://shop.test"},
			{"merchant":"Shop","campaign":"Budget","plan":"Paris","availability":"sold_out","quote":"Paris 10 Available","evidence_url":"https://shop.test"}
		]`), []model.Document{doc}
	})
	defer api.Close()
	cfg := service.Settings{Sources: []service.Source{{ID: "shop", Name: "Shop", Kind: "page", URL: root, Browser: true}}}
	p, err := service.Open(db, cfg, api.URL, "internal", nil)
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
			edition := map[string]string{"site": "", "forum": "Ongoing", "channel": strconv.Itoa(now.Year())}[task.Source]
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
@Description 无商家配置的社区批次可以跨站发现商品；拒绝借用另一帖、超深或伪造的证据。
@Create OpenCode 2026-12-13
@Param t *testing.T 测试上下文
*/
func TestDealsUnlistedLinks(t *testing.T) {
	ctx, db, now := context.Background(), openDealsTestDB(t), time.Now().UTC()
	const entry, sale, product = "https://blog.test/post", "https://vendor.test/sale", "https://shop.vendor.test/plan"
	cfg := service.Settings{Sources: []service.Source{{ID: "forum", Name: "Forum", Kind: "rss", Forum: "let", URL: "https://forum.test/feed"}}}
	api := taskServer(t, func(b testBatch, item testItem) (any, []model.Document) {
		if b.Cart || len(b.Hosts) != 0 {
			t.Error("community batch was granted merchant permissions")
		}
		var docs []model.Document
		if item.ID == "first" {
			docs = []model.Document{
				{URL: entry, Links: []string{sale}},
				{URL: sale, Text: "VPS $10/year", Official: true, Links: []string{product}},
				{URL: product, Links: []string{product + "/4"}},
				{URL: product + "/4", Links: []string{product + "/5"}},
				{URL: product + "/5", Text: "VPS $10/year"},
				{URL: product + "/fake", Parent: sale, Text: "VPS $10/year"},
			}
		}
		var offers []map[string]any
		for _, url := range []string{sale, product + "/5", product + "/fake"} {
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
	if err = db.Find(&offers).Error; err != nil || len(offers) != 1 || offers[0].VerifiedAt != nil || offers[0].Terms.PurchaseURL != product || offers[0].EvidenceRank != 1 {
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
@Description 验证批内证据隔离、漏答、重启对账、增量记账与重复投递保护。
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
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil || len(input["items"].([]any)) != 3 || input["workflow"] != "read announcement" {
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
			if reads.Add(1) == 1 {
				fmt.Fprintf(w, `{"id":%q,"state":"running","events":[{"seq":1,"step":"model_started"}],"usage":{"model_calls":1,"input_tokens":123}}`, id)
			} else {
				if r.URL.Query().Get("after_seq") != "1" {
					t.Error("lost event cursor")
				}
				fmt.Fprintf(w, `{"id":%q,"state":"succeeded","events":[{"seq":2,"step":"succeeded"}],"usage":{"model_calls":2,"input_tokens":180,"output_tokens":20}}`, id)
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
	for range 3 {
		if err = p.SyncTasks(ctx); err != nil {
			t.Fatal(err)
		}
	}
	var task model.AgentTask
	if err = db.First(&task).Error; err != nil || task.State != "partial" || !task.Ack || len(task.Events) != 2 || submits.Load() != 1 {
		t.Fatalf("task=%+v err=%v", task, err)
	}
	for _, item := range task.Items {
		if item.ID == "first" {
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
	if err = db.Where("retry_after > ?", now).Find(&retries).Error; err != nil || len(retries) != 2 {
		t.Fatalf("retries=%v %v", retries, err)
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
	p, err := service.Open(db, cfg, api.URL, "internal", nil)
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
@Description 同一页面多活动共享一次复查，拒绝错引与人工下架后的晚到结果。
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
			{"item_id":"3","status":"accepted","review":{"verdict":"valid","quote":"Summer Sale available","url":"https://shop.test/"}}]}`)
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
