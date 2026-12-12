package test

import (
	"bytes"
	"context"
	"image"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
	const empty = `{"merchants":[],"sources":[]}`
	const initial = `{"merchants":[{"id":"shop","name":"Shop","hosts":["shop.test"]}],"sources":[{"kind":"page","id":"sale","name":"Sale","url":"https://shop.test/","merchant":"shop","item_selector":".card","browser":true,"views":{"annual":"button.year"},"workflow":"annual"}]}`
	call(11, "", 403)
	call(11, initial, 403)
	start, err := service.ParseSettings([]byte(call(22, "", 200)))
	if err != nil || len(start.Sources)+len(start.Merchants) != 0 {
		t.Fatalf("expected empty registry: %+v %v", start, err)
	}
	call(22, initial, 200)
	saved := call(22, "", 200)
	ctx := context.Background()
	if err = service.Manage(ctx, 22, request.Manage{Action: "source", Key: "sale", Disabled: true}); err != nil {
		t.Fatal(err)
	}
	if err = db.Create(&model.Candidate{SourceID: "sale", Key: "stale", Hash: "old", Resume: []byte("checkpoint")}).Error; err != nil {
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
	if got := call(22, "", 200); got != saved || !strings.Contains(got, "button.year") {
		t.Fatalf("lost persisted registry: %s", got)
	}
	overview, err := service.AdminOverview(ctx)
	if err != nil || len(overview.Merchants) != 2 || len(overview.Sources) != 1 || !overview.Sources[0].State.Disabled || overview.Sources[0].Pending != 1 {
		t.Fatalf("failed import or identical reupload changed state: %+v %v", overview, err)
	}
	// 取消域名授权时丢弃曾标记为官网的下钻结果，保留原始候选。
	call(22, strings.Replace(initial, `["shop.test"]`, `["shop.test","blog.shop.test"]`, 1), 200)
	var before, after model.Candidate
	if err = db.First(&before).Error; err != nil || len(before.Resume) == 0 {
		t.Fatalf("lost checkpoint: %v", err)
	}
	call(22, initial, 200)
	if err = db.First(&after).Error; err != nil || after.Resume != nil {
		t.Fatalf("stale evidence after revocation: %v", err)
	}
	call(22, strings.Replace(initial, ".card", ".offer", 1), 200)
	overview, err = service.AdminOverview(ctx)
	if err != nil || !overview.Sources[0].State.Disabled || overview.Sources[0].Pending != 0 || overview.Audit[0].Actor != 22 {
		t.Fatalf("workflow replacement did not invalidate old candidate: %+v %v", overview, err)
	}
	call(22, empty, 200)
	overview, err = service.AdminOverview(ctx)
	if err != nil || len(overview.Sources) != 0 || len(overview.Merchants) != 2 {
		t.Fatalf("removed source still active or vendor deleted: %+v %v", overview, err)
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
